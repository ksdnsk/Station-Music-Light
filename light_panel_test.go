package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ryysel/Station-Music-Light/internal/lightwire"
)

func TestLightPanelRoundTrip(t *testing.T) {
	state, err := os.MkdirTemp("", "fm-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(state)
	state = filepath.Join(state, "airplay.music-light")
	if err = os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	socket := lightwire.Socket(filepath.Join(filepath.Dir(state), "airplay.music-command"))
	out := output{model: "yandexstation_2", count: 89}
	p := newLightPanel(state, out, true)
	stop, err := p.listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if info, e := os.Stat(socket); e != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, e)
	}
	if other, e := p.listen(socket); e == nil {
		other()
		t.Fatal("replaced active socket")
	}
	rpc := func(req lightwire.Request, status int) lightwire.Reply {
		t.Helper()
		req.ID = revision()
		c, err := net.DialTimeout("unix", socket, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err = c.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if err = json.NewEncoder(c).Encode(req); err != nil {
			t.Fatal(err)
		}
		var r lightwire.Reply
		if err = json.NewDecoder(c).Decode(&r); err != nil || r.Status != status || r.ID != req.ID {
			t.Fatal(r, err)
		}
		return r
	}
	read := lightwire.Request{Action: "read"}
	r := rpc(read, 200)
	if r.Settings.Mode != "auto" || !reflect.DeepEqual(r.Settings, r.Defaults) || r.LEDs != 89 || !r.PCM || r.InvalidFile {
		t.Fatal(r)
	}
	legacy := filepath.Join(state, "colormusic.json")
	if err = os.WriteFile(legacy, []byte(`{"enabled":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"cover", "lava", "eq", "off", "auto"} {
		cfg := lightwire.Defaults()
		cfg.Mode = mode
		cfg.Bass = 0
		cfg.Colors[0] = "#1234ab"
		req := lightwire.Request{Action: "save", Revision: r.Revision, Settings: &cfg}
		r = rpc(req, 200)
		rpc(req, 409)
		confirmed := rpc(read, 200)
		if confirmed.LastWrite != r.ID || r.Revision == req.Revision || !reflect.DeepEqual(*confirmed.Settings, cfg) {
			t.Fatal(mode)
		}
		reopened := newLightPanel(state, out, true)
		if reopened.current.Load().lastWrite != "" || reopened.current.Load().revision == r.Revision || !reflect.DeepEqual(reopened.current.Load().settings, cfg) {
			t.Fatal("restart", mode)
		}
	}
	if info, e := os.Stat(p.path); e != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, e)
	}
	if data, e := os.ReadFile(legacy); e != nil || string(data) != `{"enabled":true}` {
		t.Fatal("changed legacy AirPlay configuration")
	}
	for _, body := range []string{"{}", `{"mode":"eq"}`, strings.Repeat("x", lightwire.Limit+1)} {
		if err = os.WriteFile(p.path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		snapshot := newLightPanel(state, out, true).current.Load()
		if !snapshot.invalidFile || !reflect.DeepEqual(snapshot.settings, lightwire.Defaults()) {
			t.Fatal(snapshot)
		}
	}
}

func TestLightPanelRejectsInvalidOrUnsupportedSettings(t *testing.T) {
	p := newLightPanel(t.TempDir(), output{count: 12}, true)
	initial := p.current.Load()
	save := func(cfg lightwire.Settings, want int) {
		t.Helper()
		r := p.handle(lightwire.Request{ID: revision(), Action: "save", Revision: initial.revision, Settings: &cfg})
		if r.Status != want || p.current.Load() != initial {
			t.Fatal(r.Status, cfg)
		}
	}
	for _, change := range []func(*lightwire.Settings){
		func(s *lightwire.Settings) { s.Mode = "unknown" },
		func(s *lightwire.Settings) { s.Background = "#eff" },
		func(s *lightwire.Settings) { s.Colors[0] = "#zzzzzz" },
		func(s *lightwire.Settings) { s.Colors = nil },
		func(s *lightwire.Settings) { s.Spots = 9 },
		func(s *lightwire.Settings) { s.Speed = 0 },
		func(s *lightwire.Settings) { s.Brightness = 101 },
		func(s *lightwire.Settings) { s.Bass = -1 },
	} {
		cfg := lightwire.Defaults()
		change(&cfg)
		save(cfg, 400)
	}
	for _, body := range []string{`{"action":"read","extra":true}`, `{} {}`, strings.Repeat(" ", lightwire.Limit) + `{}`} {
		if lightwire.Decode([]byte(body), &lightwire.Request{}) == nil {
			t.Fatal("accepted invalid request")
		}
	}
	cfg := lightwire.Defaults()
	p.pcm = false
	for _, mode := range []string{"eq", "lava"} {
		cfg.Mode = mode
		save(cfg, 422)
	}
	cfg.Mode = "cover"
	p.count = 0
	save(cfg, 422)
	p.count = 12
	p.path = filepath.Join(t.TempDir(), "missing", "lights.json")
	save(cfg, 500)
}
