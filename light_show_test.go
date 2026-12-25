package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ryysel/Station-Music-Light/internal/lightwire"
)

type fakeLightMix struct {
	stock, pcm bool
	onSample   func()
}

func (m *fakeLightMix) stockPlayerAlone() bool { return m.stock }
func (m *fakeLightMix) sample(s *spectrum, _ *float64) bool {
	if m.onSample != nil {
		m.onSample()
	}
	s.bands = [8]float64{1, .1, .2, .3, .4, .5, .7, .9}
	return m.pcm
}

func testLightShow(t *testing.T) (*lightShow, *fakeLightMix) {
	t.Helper()
	state := t.TempDir()
	t.Setenv("LUNA_PLUGIN_STATE", state)
	f, err := os.CreateTemp(state, "display")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate(89 * 4); err != nil {
		t.Fatal(err)
	}
	fb := &framebufferLED{file: f, bytesPerPixel: 4}
	t.Cleanup(func() { fb.Close() })
	a := new(nativeArtwork)
	a.speechIdleUntil.Store(time.Now().Add(time.Minute).UnixNano())
	a.replacement.Store(&musicTrack{id: "123"})
	m := &fakeLightMix{pcm: true}
	d := &lightShow{art: a, mix: m, out: output{model: "yandexstation_2", count: 89, fb: fb}, receiver: newColorMusicVisualizer(), lock: state + "/playback.lock"}
	return d, m
}

func lightMode(mode string) *lightSnapshot {
	cfg := lightwire.Defaults()
	cfg.Mode = mode
	return &lightSnapshot{settings: cfg}
}

func TestLightShowSourcesAndPriority(t *testing.T) {
	d, m := testLightShow(t)
	ctx := context.Background()
	lava := lightMode("lava")
	check := func(s *lightSnapshot, want string, lit bool) {
		t.Helper()
		state := d.tick(ctx, s)
		frame, e := d.out.fb.currentFrame()
		if state != want || e != nil || (len(bytes.Trim(frame, "\x00")) > 0) != lit {
			t.Fatal(state, want, e)
		}
	}
	check(lava, "lava", true)
	check(lightMode("eq"), "eq", true)
	check(lightMode("off"), "off", false)
	check(lightMode("auto"), "auto", true)
	m.pcm = false
	check(lava, "no_pcm", false)
	d.art.color.Store(&[3]float64{1, 0, 0})
	check(lightMode("cover"), "cover", true)
	m.pcm = true
	m.onSample = func() { d.art.speechIdleUntil.Store(0) }
	check(lava, "speech", false)
	m.onSample = nil
	d.art.speechIdleUntil.Store(time.Now().Add(time.Minute).UnixNano())
	d.art.replacement.Store(nil)
	// A cached cover never makes unrelated speaker PCM a music source.
	d.nextTrackCheck = time.Now().Add(time.Minute)
	d.stockTrack = false
	m.stock = true
	check(lava, "idle", false)
	d.art.color.Store(nil)
	d.stockTrack = true
	check(lava, "lava", true)
	m.stock = false
	check(lava, "idle", false)
	d.art.replacement.Store(&musicTrack{id: "124"})
	check(lava, "lava", true)
	if _, err := d.out.fb.file.WriteAt([]byte{0, 0, 0, 75}, 0); err != nil {
		t.Fatal(err)
	}
	check(lava, "firmware", true)
	check(lightMode("off"), "off", true)
	frame, _ := d.out.fb.currentFrame()
	if frame[3] != 75 {
		t.Fatal("stock white pixel overwritten")
	}
}

func TestLightShowNativeLease(t *testing.T) {
	d, _ := testLightShow(t)
	helper := t.TempDir() + "/palette"
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nwhile read line; do case \"$line\" in null) echo false;; *) echo true;; esac; done\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LUNA_MEDIA_IO", helper)
	p := &stationPalette{}
	defer p.close()
	d.palette = p
	d.art.renderingNative.Store(true)
	d.art.color.Store(&[3]float64{1, 0, 0})
	ctx := context.Background()
	cover := lightMode("cover")
	cover.settings.Brightness = 40
	if got := d.tick(ctx, cover); got != "native" || !p.active || *p.desired != [3]float64{.4, 0, 0} {
		t.Fatal(got)
	}
	d.art.speechIdleUntil.Store(0)
	if got := d.tick(ctx, cover); got != "speech" || !p.active {
		t.Fatal(got)
	}
	d.art.speechIdleUntil.Store(time.Now().Add(time.Minute).UnixNano())
	if _, err := d.out.fb.file.WriteAt([]byte{0, 0, 0, 55}, 0); err != nil {
		t.Fatal(err)
	}
	lava := lightMode("lava")
	lava.settings.Colors[0] = "#00ff00"
	if got := d.tick(ctx, lava); got != "native_color" || !p.active || *p.desired != [3]float64{0, .85, 0} {
		t.Fatal(got)
	}
	if got := d.tick(ctx, lightMode("off")); got != "off" || p.active || p.cmd != nil {
		t.Fatal(got)
	}
	frame, _ := d.out.fb.currentFrame()
	if frame[3] != 55 {
		t.Fatal("changed native animation")
	}
}

func holdReceiver(t *testing.T, path string, delegate bool) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPlayingReceiverLock$")
	external := "0"
	if delegate {
		external = "1"
	}
	cmd.Env = append(os.Environ(), "TEST_AIRPLAY_LOCK="+path, "TEST_EXTERNAL_DISPLAY="+external)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make([]byte, len("playing\n"))
	if _, err = io.ReadFull(out, ready); err != nil || string(ready) != "playing\n" {
		t.Fatal("lock", err)
	}
	return func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLightShowAirPlayReturn(t *testing.T) {
	d, _ := testLightShow(t)
	ctx := context.Background()
	eq := lightMode("eq")
	if err := os.WriteFile(d.receiver.cfgPath, []byte(`{"enabled":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	d.receiver.cfgAt = time.Time{}
	for _, delegate := range []bool{false, true} {
		if d.tick(ctx, eq) != "eq" {
			t.Fatal("Full Music did not regain the panel")
		}
		stop := holdReceiver(t, d.lock, delegate)
		want := "airplay"
		if delegate {
			want = "delegated"
		}
		if got := d.tick(ctx, eq); got != want || d.owned != delegate {
			t.Fatal(got, want)
		}
		stop()
	}
	if d.tick(ctx, eq) != "eq" {
		t.Fatal("mode lost")
	}
}

func TestLightShowNoLateRingOff(t *testing.T) {
	var writes atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writes.Add(1) }))
	defer api.Close()
	d, m := testLightShow(t)
	d.out = output{model: "yandexmini_2", count: 12, path: "/led/ring", l: luna{api.URL, "fixture", api.Client()}}
	eq := lightMode("eq")
	ctx := context.Background()
	if d.tick(ctx, eq) != "eq" || writes.Load() != 1 {
		t.Fatal("first frame")
	}
	var stop func()
	m.onSample = func() { stop = holdReceiver(t, d.lock, false) }
	if d.tick(ctx, eq) != "airplay" || writes.Load() != 1 {
		t.Fatal("late ring write")
	}
	stop()
	m.onSample = nil
	if d.tick(ctx, eq) != "eq" || writes.Load() != 2 {
		t.Fatal("missing return")
	}
	if d.tick(ctx, lightMode("off")) != "off" || writes.Load() != 3 {
		t.Fatal("missing off")
	}
}

func TestLightShowFrequencyResponse(t *testing.T) {
	for _, count := range []int{1, 3, 8, 12, 24, 89} {
		d := lightShow{out: output{count: count}}
		if count == 89 {
			d.out.model = "yandexstation_2"
		}
		d.audio.bands[0] = 1
		cfg := lightMode("eq").settings
		cfg.Bass = 0
		silent := d.effectFrame(cfg)
		for _, pixel := range silent {
			if pixel != "#000000" {
				t.Fatal(count, pixel)
			}
		}
		cfg.Bass = 100
		active := d.effectFrame(cfg)
		if len(active) != count || slices.Equal(active, silent) {
			t.Fatal("bass missing", count)
		}
		if count > 1 && active[count-1] != "#000000" {
			t.Fatal("treble lit by bass", count)
		}
		if count == 89 && (active[7] != "#000000" || active[76] != "#000000" || active[69] == "#000000") {
			t.Fatal("expected lower left column only")
		}
	}
}

func TestLightShowReleaseAfterLogoChange(t *testing.T) {
	d, _ := testLightShow(t)
	if got := d.tick(context.Background(), lightMode("lava")); got != "lava" {
		t.Fatal(got)
	}
	fb := d.out.fb
	offset := station2PanelLEDs * 4
	if _, err := fb.file.WriteAt([]byte{111}, int64(offset)); err != nil {
		t.Fatal(err)
	}
	d.release(context.Background())
	frame, err := fb.currentFrame()
	if err != nil || len(bytes.Trim(frame[:offset], "\x00")) != 0 || frame[offset] != 111 {
		t.Fatal("failed to release only our pixels", err)
	}
}
