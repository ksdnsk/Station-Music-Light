package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestShortNextFromCurrentReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maind.log")
	start := time.Now().UTC().Truncate(time.Millisecond)
	hit := "[command_spotter_capability.cpp:309] Command phrase spotted: дальше"
	handled := "[directive_sequencer.cpp:758] routeDirective (xx01234567)alice_request.TEXT_INPUT via AliceCapability"
	put := func(tick time.Duration, msg string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := fmt.Fprintf(f, "[2098:2131] [%s] [sdk] [info] %s\n", start.Add(tick).Format("2006-01-02 15:04:05.000"), msg); err != nil {
			t.Fatal(err)
		}
	}
	events := replacementLog{since: start}
	check := func(after time.Duration, want bool) {
		t.Helper()
		if got := events.poll(path, start.Add(after)) == "next"; got != want {
			t.Fatalf("at %s: ready=%v, want %v", after, got, want)
		}
	}
	put(-time.Second, hit)
	put(0, "[other.cpp:309] Command phrase spotted: дальше")
	put(0, hit+" пожалуйста")
	check(time.Second, false)
	put(2*time.Second, hit)
	check(2200*time.Millisecond, false)
	check(2800*time.Millisecond, true)
	put(2850*time.Millisecond, handled)
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	put(2900*time.Millisecond, "unrelated")
	check(3*time.Second, false)
	put(4*time.Second, hit)
	check(5*time.Second, true)
	check(9*time.Second, false)
}

func TestNativeVoiceStopDuringReplacement(t *testing.T) {
	const voice = "listen.VOICE_INPUT via AliceCapability"
	const pause = "player_pause.activation via LegacyPlayerDirectiveHandler"
	const clear = "clear_queue.activation via AliceCapability"
	const text = "alice_request.TEXT_INPUT via AliceCapability"
	const nativePause = "playback_pause via PlaybackControlCapability"
	const nativeStop = "audio_stop via AudioPlayerCapability"
	type event struct {
		ms    int
		route string
	}
	cases := []struct {
		name string
		rows []event
		want string
	}{
		{"native music stop", []event{{120, text}, {501, nativePause}, {502, nativeStop}}, "stop"},
		{"native music without command", []event{{501, nativePause}, {502, nativeStop}}, ""},
		{"native pause only", []event{{120, text}, {501, nativePause}}, ""},
		{"native audio stop only", []event{{120, text}, {501, nativeStop}}, ""},
		{"mixed protocols", []event{{120, text}, {501, pause}, {502, nativeStop}}, ""},
		{"native stop wrong handler", []event{{120, text}, {501, nativePause}, {502, "audio_stop via Other"}}, ""},
		{"native stop after new selection", []event{{120, text}, {450, nativePause}, {475, "audio_play via AudioPlayerCapability"}, {502, nativeStop}}, ""},
		{"same stop pair", []event{{120, voice}, {501, pause}, {502, clear}}, "stop"},
		{"old replacement", []event{{-700, voice}, {-230, pause}, {-229, clear}}, ""},
		{"text stop after handoff", []event{{120, "alice_request.TEXT_INPUT via AliceCapability"}, {501, pause}, {502, clear}}, "stop"},
		{"plugin explicit pause without text request", []event{{501, pause}, {502, clear}}, ""},
		{"text request before handoff", []event{{-120, "alice_request.TEXT_INPUT via AliceCapability"}, {501, pause}, {502, clear}}, ""},
		{"pause only", []event{{120, voice}, {501, pause}}, ""},
		{"queue clear only", []event{{120, voice}, {502, clear}}, ""},
		{"different dialog", []event{{120, voice}, {350, pause}, {400, voice}, {502, clear}}, ""},
		{"new native playback", []event{{120, voice}, {300, "audio_play.activation via AliceCapability"}, {501, pause}, {502, clear}}, ""},
		{"unrelated route", []event{{120, voice}, {501, "player_pause.activation via Other"}, {502, clear}}, ""},
		{"unpaired times", []event{{120, voice}, {200, pause}, {600, clear}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "maind.log")
			start := time.Now().UTC().Truncate(time.Millisecond)
			var log string
			for _, e := range tc.rows {
				log += fmt.Sprintf("[1:2] [%s] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (id)%s\n", start.Add(time.Duration(e.ms)*time.Millisecond).Format("2006-01-02 15:04:05.000"), e.route)
			}
			if err := os.WriteFile(path, []byte(log), 0600); err != nil {
				t.Fatal(err)
			}
			s := replacementLog{since: start}
			if got := s.poll(path, start.Add(time.Second)); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestGroupTextStopFromDeviceLog(t *testing.T) {
	start := time.Date(2026, 12, 6, 10, 53, 3, 0, time.UTC)
	const data = `[2098:2131] [2026-12-06 10:53:14.256] [sdk] [info] [directive_sequencer.cpp:758] routeDirective (x)alice_request.TEXT_INPUT via AliceCapability, vins=fixture
[2098:2131] [2026-12-06 10:53:14.938] [sdk] [info] [directive_sequencer.cpp:758] routeDirective (y)player_pause via LegacyPlayerDirectiveHandler, vins=fixture
[2098:2131] [2026-12-06 10:53:14.939] [sdk] [info] [directive_sequencer.cpp:758] routeDirective (z)clear_queue via AliceCapability, vins=fixture
`
	path := filepath.Join(t.TempDir(), "maind.log")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	s := replacementLog{since: start}
	if got := s.poll(path, start.Add(12*time.Second)); got != "stop" {
		t.Fatalf("stop ignored: %q", got)
	}
}
