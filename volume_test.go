package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const sampleRequest = "00000000-0000-0000-0000-000000000022"
const sampleOther = "00000000-0000-0000-0000-000000000077"
const downRoute = "[sdk] [info] [directive_sequencer.cpp:767] routeDirective (xx00112233)sound_quiter.activation via VolumeCapability, vins=" + sampleRequest
const incomingDown = "[glagol_endpoint_protocol] [info] [endpoint_protocol_handler.cpp:243] Handling directive: sound_quiter from: device"
const incomingUp = "[glagol_endpoint_protocol] [info] [endpoint_protocol_handler.cpp:166] Handling directive: sound_louder from: device"
const upRoute = "[sdk] [info] [directive_sequencer.cpp:758] routeDirective (xxaabbccdd)sound_louder.command via VolumeCapability, vins=" + sampleOther

func levelEvent(step int, source, id string) string {
	return fmt.Sprintf("[volume] [info] [volume_capability.cpp:506] onVolumeChanged: platformVolume: %d, source: %s, stream: MEDIA, isMuted: 0, requestId: %s", step, source, id)
}
func volumeLine(at time.Time, msg string) []byte {
	return []byte("[1:2] [" + at.UTC().Format("2006-01-02 15:04:05.000") + "] " + msg)
}
func playingGroup() musicTrack {
	return musicTrack{state: "active", group: sessionFingerprint("today"), id: "42"}
}

type fakeLevel struct{ level, writes, reads atomic.Int32 }

func mockLuna(t *testing.T, initial int) (luna, *fakeLevel) {
	t.Helper()
	f := new(fakeLevel)
	f.level.Store(int32(initial))
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Luna-Token") != "" {
			t.Error("leaked private runtime token")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/volume":
			f.reads.Add(1)
		case "POST /api/volume/set":
			var req struct {
				Percent int32 `json:"percent"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				http.Error(w, "bad", 400)
				return
			}
			f.writes.Add(1)
			f.level.Store(req.Percent)
		default:
			t.Error("unexpected Luna request", r.URL)
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"percent":%d}`, f.level.Load())
	}))
	t.Cleanup(h.Close)
	m, ok := (luna{h.URL + "/api/runtime/airplay.music-light", "secret", h.Client()}).localMixer()
	if !ok {
		t.Fatal("valid loopback")
	}
	return m, f
}

func proofsFor(ns ...*volumeNotice) *volumeHistory {
	h := new(volumeHistory)
	for _, n := range ns {
		if n != nil {
			h.remember(*n)
		}
	}
	return h
}

func TestPhysicalVolumeSequence(t *testing.T) {
	// Actual sequence, 12 Dec: the first button was local. The firmware then
	// cloned one voice request with different starting volumes in each room.
	now := time.Now().UTC()
	ctx := context.Background()
	source := volumeGuard{level: 80}
	source.observe(volumeLine(now.Add(-6500*time.Millisecond), levelEvent(15, "button", "")), now.Add(-6500*time.Millisecond), playingGroup)
	if source.level != 75 || source.pending != nil || source.announce(now, nil, playingGroup) != nil {
		t.Fatal("button altered another room")
	}
	source.observe(volumeLine(now, downRoute), now, playingGroup)
	source.observe(volumeLine(now, levelEvent(14, "voice", sampleRequest)), now, playingGroup)
	speech := &volumeIntent{now, volumeAction(commandPhrase("Алиса, тише!")), volumeFingerprint(sampleRequest)}
	n := source.announce(now, speech, playingGroup)
	if n == nil || source.pending != nil || source.level != 70 || source.announce(now, speech, playingGroup) != nil {
		t.Fatal("issuer must keep exactly one change", source)
	}
	for _, prior := range []int{70, 80} {
		room := volumeGuard{level: prior}
		m, f := mockLuna(t, prior-10)
		for _, msg := range []string{incomingDown, downRoute, levelEvent((prior-10)/5, "voice", sampleRequest)} {
			room.observe(volumeLine(now, msg), now, playingGroup)
		}
		for range 2 {
			room.reconcile(ctx, now, proofsFor(n), m, playingGroup, func() {})
		}
		if f.level.Load() != int32(prior) || f.writes.Load() != 1 {
			t.Fatal(prior, room, f)
		}
	}
}

func TestShortVolumeRoundTrip(t *testing.T) {
	now := time.Now()
	first := now.Add(-530 * time.Millisecond)
	issuer := volumeGuard{level: 70}
	leader := volumeGuard{level: 30}
	issuer.observe(volumeLine(first, "[sdk] [info] [command_spotter_capability.cpp:99] Command phrase spotted: громче"), now, playingGroup)
	issuer.observe(volumeLine(first.Add(228*time.Millisecond), upRoute), now, playingGroup)
	notice := issuer.announce(now, nil, playingGroup)
	if notice == nil {
		t.Fatal("missing spotter evidence")
	}
	for _, msg := range []string{incomingUp, upRoute, upRoute, upRoute} {
		for _, v := range []*volumeGuard{&issuer, &leader} {
			v.observe(volumeLine(now, msg), now, playingGroup)
		}
	}
	issuer.observe(volumeLine(now, levelEvent(16, "voice", sampleOther)), now, playingGroup)
	leader.observe(volumeLine(now, levelEvent(8, "voice", sampleOther)), now, playingGroup)
	if issuer.pending != nil || issuer.level != 80 || leader.announce(now, nil, playingGroup) != nil {
		t.Fatal("return to issuer or repeat broadcast", issuer, leader)
	}
	m, f := mockLuna(t, 40)
	leader.reconcile(context.Background(), now, proofsFor(notice), m, playingGroup, func() {})
	if f.level.Load() != 30 || f.writes.Load() != 1 {
		t.Fatal("leader kept a forwarded request", leader)
	}
}

func TestVolumeOptOut(t *testing.T) {
	for _, text := range []string{"тише везде", "сделай громче на кухне", "Алиса, громкость на 5 в спальне", "громкость 3 на всех колонках", "поставь трек Тише", "не делай громче", "громкость 15", "погромче и дальше"} {
		if playbackIntent(text) == "volume" {
			t.Fatal(text)
		}
	}
	for _, text := range []string{"Сделай потише!", "Алиса, прибавь громкость", "Громкость на пять", "громкость 20 процентов", "Громкость 40%", "Алиса, добавь громкости"} {
		if playbackIntent(text) != "volume" {
			t.Fatal(text)
		}
	}
	now := time.Now()
	guard := volumeGuard{level: 60}
	guard.observe(volumeLine(now, downRoute), now, playingGroup)
	for _, s := range []*volumeIntent{nil, {now, "sound_quiter", volumeFingerprint(sampleOther)}, {now, "sound_louder", volumeFingerprint(sampleRequest)}, {now.Add(-3 * time.Second), "sound_quiter", volumeFingerprint(sampleRequest)}} {
		if guard.announce(now, s, playingGroup) != nil {
			t.Fatal("unconfirmed scope")
		}
	}
	for _, base := range []string{"http://192.168.1.1:8099", "http://example.org", "http://127.0.0.1:8099/api/runtime/other", "http://127.0.0.1@example.org/api/runtime/airplay.music-light"} {
		if _, ok := (luna{base, "secret", http.DefaultClient}).localMixer(); ok {
			t.Fatal(base)
		}
	}
}

func TestVolumeNeverOverwritesNewerControls(t *testing.T) {
	for _, scenario := range []string{"same level local button", "button after read", "new level", "late", "old proof", "different track", "solo", "inactive", "unrelated proof", "wrong session", "without remote", "wrong request", "initial snapshot", "untrusted prior", "wrong direction", "no proof", "disconnected"} {
		t.Run(scenario, func(t *testing.T) {
			now := time.Now()
			v := volumeGuard{level: 80}
			d := volumeNotice{now, playingGroup().group, "42", volumeFingerprint(sampleRequest)}
			notice := &d
			m, f := mockLuna(t, 70)
			track := playingGroup
			drain := func() {}
			msg := levelEvent(14, "voice", sampleRequest)
			if scenario != "without remote" {
				v.observe(volumeLine(now, incomingDown), now, playingGroup)
			}
			v.observe(volumeLine(now, downRoute), now, playingGroup)
			switch scenario {
			case "wrong request":
				msg = levelEvent(14, "voice", sampleOther)
			case "initial snapshot":
				v.since = now
			case "untrusted prior":
				v.level = -1
			case "wrong direction":
				v.level = 65
			}
			v.observe(volumeLine(now, msg), now, playingGroup)
			switch scenario {
			case "same level local button":
				v.observe(volumeLine(now, levelEvent(14, "button", "")), now, playingGroup)
			case "button after read":
				drain = func() { v.observe(volumeLine(now, levelEvent(14, "button", "")), now, playingGroup) }
			case "new level":
				f.level.Store(65)
			case "late":
				now = now.Add(time.Second)
			case "old proof":
				d.at = now.Add(-time.Second)
			case "different track":
				track = func() musicTrack { x := playingGroup(); x.id = "12"; return x }
			case "solo":
				track = func() musicTrack { return musicTrack{id: "42", state: "active"} }
			case "inactive":
				track = func() musicTrack { return musicTrack{state: "airplay"} }
			case "unrelated proof":
				d.request = volumeFingerprint(sampleOther)
			case "wrong session":
				d.session = sessionFingerprint("other")
			case "no proof":
				notice = nil
			case "disconnected":
				m.url = "http://127.0.0.1:1"
			}
			v.reconcile(context.Background(), now, proofsFor(notice), m, track, drain)
			if f.writes.Load() != 0 {
				t.Fatal(scenario, v)
			}
		})
	}
}

func TestLocalVolumeProofThroughGroupTLS(t *testing.T) {
	cfg := testGroupTLS(t)
	members := []string{"127.0.0.83", "127.0.0.84"}
	a := musicGroup{Self: members[0], Members: members, tls: cfg}
	b := musicGroup{Self: members[1], Members: members, tls: cfg}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); b.listen(ctx, fullPlayer{}) }()
	defer func() { cancel(); <-done }()
	n := volumeNotice{time.Now(), playingGroup().group, "42", volumeFingerprint(sampleRequest)}
	b.use.Lock()
	defer b.use.Unlock()
	for ctx.Err() == nil {
		a.announceLocal(ctx, n)
		time.Sleep(15 * time.Millisecond)
		if b.localVolume.confirms(time.Now(), n) {
			return
		}
	}
	t.Fatal("no notice during playback")
}

func TestActivatedLocalStep(t *testing.T) {
	for _, tc := range []struct {
		name, action  string
		initial, want int
	}{
		{"down from half", "sound_quiter", 75, 70}, {"up", "sound_louder", 40, 50}, {"upper limit", "sound_louder", 100, 100}, {"lower limit", "sound_quiter", 0, 0}, {"Luna refuses cancel", "sound_louder", 40, 40}, {"firmware won", "sound_louder", 40, 50}, {"new local button", "sound_louder", 40, 45}, {"new input even if same level", "sound_louder", 40, 40}, {"route ended", "sound_quiter", 75, 75}, {"numeric stays native", "sound_set_level", 40, 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := mockLuna(t, tc.initial)
			route := playingGroup()
			control := volumeControl{mixer: m, track: func() musicTrack { return route }}
			var claims atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var args map[string]string
				if r.Method != "POST" || r.URL.Path != "/command/cancel" || r.Header.Get("X-Luna-Token") != "fixture" || json.NewDecoder(r.Body).Decode(&args) != nil || args["request_id"] != sampleRequest {
					t.Error("unexpected claim")
				}
				claims.Add(1)
				if tc.name == "Luna refuses cancel" {
					w.WriteHeader(403)
					return
				}
				w.WriteHeader(204)
			}))
			defer server.Close()
			ctx := context.Background()
			now := time.Now()
			control.claim(ctx, luna{server.URL, "fixture", server.Client()}, sampleRequest, volumeIntent{now, tc.action, volumeFingerprint(sampleRequest)})
			if tc.action == "sound_set_level" && claims.Load() != 0 {
				t.Fatal("claimed absolute level")
			}
			control.apply(ctx, now, func() {})
			if f.writes.Load() != 0 {
				t.Fatal("did not wait for firmware")
			}
			switch tc.name {
			case "firmware won":
				f.level.Store(50)
				control.generation.Add(1)
			case "new local button":
				f.level.Store(45)
			case "route ended":
				route = musicTrack{}
			}
			for range 2 {
				control.apply(ctx, time.Now().Add(400*time.Millisecond), func() {
					if tc.name == "new input even if same level" {
						control.generation.Add(1)
					}
				})
			}
			if f.level.Load() != int32(tc.want) || f.writes.Load() > 1 || (tc.name == "firmware won" && f.writes.Load() != 0) {
				t.Fatal(f)
			}
		})
	}
}

func TestOnlyFinalLocalVolumeWithRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	frames := make(chan map[string]any, 12)
	var claims atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/command/cancel":
			claims.Add(1)
			w.WriteHeader(204)
		case "/speech/next":
			select {
			case f := <-frames:
				json.NewEncoder(w).Encode(f)
			case <-r.Context().Done():
			}
		default:
			t.Error("unexpected API")
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	m, _ := mockLuna(t, 40)
	art := new(nativeArtwork)
	control := volumeControl{mixer: m, track: playingGroup}
	art.volumeControl.Store(&control)
	done := make(chan struct{})
	var idle atomic.Int64
	go func() {
		defer close(done)
		observeSpeech(ctx, luna{server.URL, "fixture", server.Client()}, &idle, new(atomic.Uint64), art)
	}()
	defer func() { cancel(); <-done }()
	for _, s := range []map[string]any{
		{"transcript": "тише", "final": true, "initial_snapshot": true, "request_id": sampleOther},
		{"transcript": "тише", "final": false, "request_id": sampleOther},
		{"transcript": "тише везде", "final": true, "request_id": sampleOther},
		{"transcript": "громче на кухне", "final": true, "request_id": sampleOther},
		{"transcript": "тише", "final": true, "source": "command"},
		{"transcript": "тише", "final": true, "request_id": ""},
		{"transcript": "Алиса, тише!", "final": true, "request_id": sampleRequest},
		{"transcript": "Алиса, тише!", "final": true, "request_id": sampleRequest},
	} {
		s["phase"] = "recognition"
		frames <- s
	}
	frames <- map[string]any{"phase": "idle"}
	for idle.Load() == 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	if ctx.Err() != nil || claims.Load() != 1 || control.pending == nil || control.pending.after != 30 || control.intent.Load().request != volumeFingerprint(sampleRequest) {
		t.Fatal("wrong request claimed", claims.Load())
	}
}

func TestVolumeBurst(t *testing.T) {
	// The second notification overtakes the first. Neither changing a button
	// between events nor addressing every room may be rolled back by the burst.
	for _, mode := range []string{"rapid", "button", "all rooms first", "different route", "all rooms last"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now()
			first := now.Add(-310 * time.Millisecond)
			room := volumeGuard{level: 80}
			route := playingGroup()
			track := func() musicTrack { return route }
			feed := func(at time.Time, msgs ...string) {
				for _, s := range msgs {
					room.observe(volumeLine(at, s), now, track)
				}
			}
			a := volumeNotice{first, route.group, route.id, volumeFingerprint(sampleRequest)}
			feed(first, incomingDown, downRoute, levelEvent(14, "voice", sampleRequest))
			if mode == "button" {
				feed(now, levelEvent(13, "button", ""))
			}
			if mode == "different route" {
				route.id = "52"
			}
			feed(now, incomingDown, strings.Replace(downRoute, sampleRequest, sampleOther, 1), levelEvent(12, "voice", sampleOther))
			b := volumeNotice{now, route.group, route.id, volumeFingerprint(sampleOther)}
			h := new(volumeHistory)
			if mode != "all rooms last" {
				h.remember(b)
			}
			if mode != "all rooms first" {
				h.remember(a)
			}
			m, f := mockLuna(t, 60)
			room.reconcile(context.Background(), now, h, m, track, func() {})
			want := map[string]int32{"rapid": 80, "button": 65, "all rooms first": 70, "different route": 70, "all rooms last": 60}[mode]
			if got := f.level.Load(); got != want || f.writes.Load() > 1 {
				t.Fatalf("got %d, want %d", got, want)
			}
		})
	}
}

func TestVolumeRapidClaims(t *testing.T) {
	m, f := mockLuna(t, 35)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer server.Close()
	c := volumeControl{mixer: m, track: playingGroup}
	l := luna{server.URL, "fixture", server.Client()}
	ctx := context.Background()
	for _, id := range []string{sampleRequest, sampleOther, sampleRequest} {
		c.heard(ctx, l, time.Now(), "", "recognition", id, "Алиса, громче")
	}
	c.apply(ctx, time.Now().Add(400*time.Millisecond), func() {})
	if f.level.Load() != 50 || f.writes.Load() != 1 {
		t.Fatalf("got %d after two requests plus duplicate", f.level.Load())
	}
}

func TestVolumeWorkerOnGroupReplacement(t *testing.T) {
	// Run two real log consumers and the offer listener against independent
	// loopback Luna mixers. Only the issuer has the spotter line, and the
	// follower changes level before the separately authenticated proof arrives.
	cfg := testGroupTLS(t)
	members := []string{"127.0.0.85", "127.0.0.86"}
	a := musicGroup{Self: members[0], Members: members, tls: cfg}
	b := musicGroup{Self: members[1], Members: members, tls: cfg}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	done := make(chan struct{}, 3)
	started := 0
	defer func() {
		cancel()
		for i := 0; i < started; i++ {
			<-done
		}
	}()
	wait := func(ready func() bool) {
		t.Helper()
		for !ready() {
			if ctx.Err() != nil {
				t.Fatal("volume worker did not converge")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	worker := func(g *musicGroup, initial int) (*fakeLevel, func(...string)) {
		m, f := mockLuna(t, initial)
		m.url += "/api/runtime/airplay.music-light"
		path := filepath.Join(t.TempDir(), "maind.log")
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { file.Close() })
		art := &nativeArtwork{volumeAPI: m, rooms: g}
		active := playingGroup()
		art.replacement.Store(&active)
		p := fullPlayer{art: art, state: func() musicTrack { return musicTrack{state: "paused"} }}
		started++
		go func() { g.watchVolume(ctx, p, path); done <- struct{}{} }()
		wait(func() bool { return f.reads.Load() > 0 })
		return f, func(lines ...string) {
			t.Helper()
			for _, msg := range lines {
				if _, err := fmt.Fprintln(file, string(volumeLine(time.Now(), msg))); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	started++
	go func() { b.listen(ctx, fullPlayer{}); done <- struct{}{} }()
	first, issue := worker(&a, 35)
	second, accept := worker(&b, 60)
	ready := volumeNotice{time.Now(), playingGroup().group, "42", volumeFingerprint(sampleRequest)}
	wait(func() bool { a.announceLocal(ctx, ready); return b.localVolume.confirms(time.Now(), ready) })
	second.level.Store(70)
	accept(incomingUp, upRoute, levelEvent(14, "voice", sampleOther))
	first.level.Store(40)
	issue("[sdk] [info] [command_spotter_capability.cpp:99] Command phrase spotted: громче", upRoute, levelEvent(8, "voice", sampleOther))
	wait(func() bool { return second.level.Load() == 60 })
	if first.writes.Load() != 0 || first.level.Load() != 40 || second.writes.Load() != 1 {
		t.Fatal("incorrect remote correction")
	}
}

func TestVolumeAbsoluteSettingIsLocalOnlyWithMatchingProof(t *testing.T) {
	now := time.Now()
	activation := strings.Replace(downRoute, "sound_quiter", "sound_set_level", 1)
	issuer := volumeGuard{level: 75}
	issuer.observe(volumeLine(now, activation), now, playingGroup)
	proof := issuer.announce(now, &volumeIntent{now, volumeAction(commandPhrase("Алиса, громкость на три!")), volumeFingerprint(sampleRequest)}, playingGroup)
	if proof == nil {
		t.Fatal("absolute level was not recognized")
	}
	for _, msg := range []string{levelEvent(6, "voice", sampleRequest), strings.Replace(levelEvent(6, "voice", sampleRequest), "isMuted: 0", "isMuted: 1", 1)} {
		m, f := mockLuna(t, 30)
		v := volumeGuard{level: 55}
		for _, row := range []string{strings.Replace(incomingDown, "sound_quiter", "sound_set_level", 1), activation, msg} {
			v.observe(volumeLine(now, row), now, playingGroup)
		}
		v.reconcile(context.Background(), now, proofsFor(), m, playingGroup, func() {})
		if f.writes.Load() != 0 {
			t.Fatal("unconfirmed absolute change undone")
		}
		v.reconcile(context.Background(), now, proofsFor(proof), m, playingGroup, func() {})
		if strings.Contains(msg, "isMuted: 1") {
			if f.writes.Load() != 0 {
				t.Fatal("unmuted other speaker")
			}
		} else if f.level.Load() != 55 {
			t.Fatal("did not restore other speaker")
		}
	}
}

func TestVolumeAfterLongNativeStatusGap(t *testing.T) {
	// The follower's last status was at 10:07:04.927. The next one came
	// only at 10:09:14.039, immediately before the actual stop. During the
	// silence a numeric request at 10:08:24 and a relative one at 10:08:32
	// both changed the other rooms on dev.1.
	now := time.Now()
	snapshot := now.Add(-122 * time.Second)
	t1 := playingGroup()
	t1.id = "148345"
	t1.followerID = t1.id
	hb := &followerPlayback{id: t1.id, updated: now.Add(-79583 * time.Millisecond)}
	track := func() musicTrack { return followerVolumeRoute(t1, hb, snapshot, now, false) }
	if followerVolumeRoute(t1, hb, snapshot, now, true).id != "" {
		t.Fatal("claimed speech with only stale state")
	}
	for _, tc := range []struct {
		req, action   string
		before, after int
	}{{sampleRequest, "sound_set_level", 10, 20}, {sampleOther, "sound_quiter", 20, 10}} {
		m, f := mockLuna(t, tc.after)
		v := volumeGuard{level: tc.before}
		d := volumeNotice{now, t1.group, t1.id, volumeFingerprint(tc.req)}
		for _, row := range []string{strings.Replace(incomingDown, "sound_quiter", tc.action, 1), strings.NewReplacer("sound_quiter", tc.action, sampleRequest, tc.req).Replace(downRoute), levelEvent(tc.after/5, "voice", tc.req)} {
			v.observe(volumeLine(now, row), now, track)
		}
		v.reconcile(context.Background(), now, proofsFor(), m, track, func() {})
		if f.writes.Load() != 0 {
			t.Fatal("changed without a peer claim")
		}
		v.reconcile(context.Background(), now, proofsFor(&d), m, track, func() {})
		if f.level.Load() != int32(tc.before) || f.writes.Load() != 1 {
			t.Fatal("lost correction after long playback", tc)
		}
	}
	for _, latest := range []string{"", "another"} {
		hb = &followerPlayback{id: latest, updated: now}
		if track().id != "" {
			t.Fatal("ignored stop or new stream")
		}
	}
}

func TestVolumeMixerLagAndButton(t *testing.T) {
	for _, button := range []bool{false, true} {
		now := time.Now()
		m, f := mockLuna(t, 10)
		v := volumeGuard{level: 10}
		d := volumeNotice{now, playingGroup().group, "42", volumeFingerprint(sampleRequest)}
		h := proofsFor(&d)
		for _, row := range []string{incomingDown, downRoute, levelEvent(0, "voice", sampleRequest)} {
			v.observe(volumeLine(now, row), now, playingGroup)
		}
		// SDK changed the output to 0; Luna still sees the preceding 10.
		v.reconcile(context.Background(), now, h, m, playingGroup, func() {})
		if f.writes.Load() != 0 {
			t.Fatal("wrote before confirmation")
		}
		f.level.Store(0)
		if button {
			v.observe(volumeLine(now, levelEvent(0, "button", "")), now, playingGroup)
		}
		for range 2 {
			v.reconcile(context.Background(), now, h, m, playingGroup, func() {})
		}
		if button && f.writes.Load() != 0 || !button && (f.writes.Load() != 1 || f.level.Load() != 10) {
			t.Fatal(button, f.level.Load(), f.writes.Load())
		}
	}
}

func TestVolumeDeliveryResendsUnacknowledgedProof(t *testing.T) {
	cfg := testGroupTLS(t)
	members := []string{"127.0.0.87", "127.0.0.88"}
	a := musicGroup{Self: members[0], Members: members, tls: cfg}
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.ParseIP(members[1]), Port: 18763})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	l.SetDeadline(time.Now().Add(2 * time.Second))
	n := volumeNotice{time.Now(), playingGroup().group, "42", volumeFingerprint(sampleRequest)}
	done := make(chan struct{})
	go func() { defer close(done); a.announceLocal(context.Background(), n) }()
	var history volumeHistory
	for i := 0; i < 2; i++ {
		raw, e := l.AcceptTCP()
		if e != nil {
			t.Fatal(e)
		}
		c := tls.Server(raw, cfg)
		c.SetDeadline(time.Now().Add(time.Second))
		msg, e := recvGroup(c, "local-volume")
		if e != nil {
			c.Close()
			t.Fatal(e)
		}
		if msg.VolumeRequest != n.request || msg.Session != n.session || msg.Track != n.track {
			c.Close()
			t.Fatal("wrong proof")
		}
		history.remember(volumeNotice{n.at.Add(time.Duration(i) * 100 * time.Millisecond), msg.Session, msg.Track, msg.VolumeRequest})
		if i == 1 {
			msg.Op = "volume-received"
			if err := sendGroup(c, msg); err != nil {
				c.Close()
				t.Fatal(err)
			}
		}
		c.Close()
	}
	<-done
	if !history.confirms(n.at, n) || history.confirms(n.at.Add(volumeWindow+time.Millisecond), n) {
		t.Fatal("retry changed proof lifetime")
	}
}

func TestVolumeBaselineAfterLogGap(t *testing.T) {
	// A plausible missing input from the partial 10 -> 0 trace. Losing
	// the initial 10% event must not leave the old zero in memory forever.
	for _, scenario := range []string{"missed initial level", "button during GET", "route during GET", "change pending"} {
		t.Run(scenario, func(t *testing.T) {
			m, f := mockLuna(t, 10)
			v := volumeGuard{level: 0}
			input := func(msg string) { now := time.Now(); v.observe(volumeLine(now, msg), now, playingGroup) }
			down := func() { input(incomingDown); input(downRoute); input(levelEvent(0, "voice", sampleRequest)) }
			if scenario == "change pending" {
				v.level = 10
				down()
				f.level.Store(0)
			}
			v.refreshLevel(context.Background(), m, func() {
				switch scenario {
				case "button during GET":
					input(levelEvent(3, "button", ""))
				case "route during GET":
					input(incomingDown)
				}
			})
			if scenario == "button during GET" {
				if v.level != 15 {
					t.Fatal("overwrote button")
				}
				return
			}
			if scenario == "route during GET" {
				if v.level != 0 {
					t.Fatal("raced incoming command")
				}
				return
			}
			if scenario == "change pending" {
				if f.reads.Load() != 0 || len(v.pending) != 1 {
					t.Fatal("queried during change")
				}
			} else {
				f.level.Store(0)
				down()
			}
			proof := volumeNotice{time.Now(), playingGroup().group, "42", volumeFingerprint(sampleRequest)}
			v.reconcile(context.Background(), time.Now(), proofsFor(&proof), m, playingGroup, func() {})
			if f.writes.Load() != 1 || f.level.Load() != 10 {
				t.Fatal("did not restore confirmed baseline")
			}
		})
	}
}
