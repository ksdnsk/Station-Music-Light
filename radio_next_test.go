package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func spottedNext(at time.Time) string {
	return fmt.Sprintf("[1:2] [%s] [sdk] [info] [command_spotter_capability.cpp:309] Command phrase spotted: дальше\n", at.UTC().Format("2006-01-02 15:04:05.000"))
}

// Mini 2: during a studio replacement, a spotter hit without TEXT_INPUT
// reached the short command relay. Another hit followed 2083 ms later.
func TestReplacementNextDestination(t *testing.T) {
	const nextSong = "включи группу кис кис песня дура"
	for _, tc := range []struct {
		name  string
		queue replacementQueue
		want  string
	}{
		{"radio", radioQueue, nextSong}, {"music", musicQueue, "дальше"}, {"idle", noQueue, ""},
		{"new voice", radioQueue, ""}, {"new text", radioQueue, ""}, {"route", radioQueue, ""},
		{"new track", radioQueue, ""}, {"stop", radioQueue, ""}, {"airplay", radioQueue, ""},
		{"ended", radioQueue, ""}, {"voice", radioQueue, nextSong}, {"wrong voice", radioQueue, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "maind.log")
			hit := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Second)
			write := func(name, line string) {
				t.Helper()
				if err := os.WriteFile(name, []byte(line), 0600); err != nil {
					t.Fatal(err)
				}
			}
			art := new(nativeArtwork)
			song := &musicTrack{state: "active", id: "50941920"}
			art.replacement.Store(song)
			state := musicTrack{state: "empty"}
			interrupts := new(atomic.Uint64)
			quiet := func() bool { return interrupts.Load() == 0 && state.quiet() }
			control := &radioControl{active: func() bool { return quiet() && art.replacement.Load() == song }}
			if tc.queue == radioQueue {
				art.radioControl.Store(control)
			}
			if tc.name == "voice" || tc.name == "wrong voice" {
				id := sampleRequest
				if tc.name == "wrong voice" {
					id = sampleOther
				}
				write(path+".1", routeEvent(hit.Add(-time.Second), "listen.VOICE_INPUT", id))
				control.claimed.Store(&radioNext{at: hit, request: sessionFingerprint(sampleRequest)})
			} else {
				write(path+".1", spottedNext(hit))
			}
			write(path, "")
			ctx, cancel := context.WithTimeout(context.Background(), 850*time.Millisecond)
			defer cancel()
			var sent []string
			p := fullPlayer{art: art, interrupts: interrupts, state: func() musicTrack { return state }, command: func(_ context.Context, word string, allowed func() bool) error {
				now := time.Now()
				switch tc.name {
				case "new voice":
					write(path, routeEvent(now, "listen.VOICE_INPUT", sampleOther))
				case "new text":
					write(path, routeEvent(now, "alice_request.TEXT_INPUT", sampleOther))
				case "route":
					write(path, strings.Replace(routeEvent(now, "start_multiroom", sampleOther), "AliceCapability", "MultiroomCapability", 1))
				case "new track":
					state = musicTrack{state: "active", id: "77"}
				case "stop":
					interrupts.Add(1)
				case "airplay":
					state = musicTrack{state: "airplay"}
				case "ended":
					art.replacement.Store(nil)
				}
				if !allowed() {
					return errMusicSuperseded
				}
				sent = append(sent, word)
				// The native response can take several seconds. A duplicate
				// detection must not cause another submission in that gap.
				write(path, spottedNext(now.Add(-550*time.Millisecond)))
				return nil
			}}
			submitted := p.watchTransport(ctx, ctx, hit.Add(-4*time.Second), quiet, path, tc.queue)
			var want []string
			if tc.want != "" {
				want = []string{tc.want}
			}
			if !slices.Equal(sent, want) || submitted.IsZero() != (tc.want == "") {
				t.Fatalf("commands %q want %q", sent, want)
			}
		})
	}
}

func TestRadioVoiceOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, phrase, source string
		active               bool
		status, claims       int
		interrupted          bool
	}{
		{"claimed", "Алиса, дальше!", "voice", true, 204, 1, false},
		{"declined", "следующая песня", "voice", true, 409, 1, true},
		{"no longer ours", "следующий трек", "voice", false, 204, 0, true},
		{"local spotter", "дальше", "command", true, 204, 0, false},
		{"room", "следующая песня на кухне", "voice", true, 204, 0, false},
		{"stop", "хватит", "voice", true, 204, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			art := new(nativeArtwork)
			radio := &radioControl{active: func() bool { return tc.active }}
			art.radioControl.Store(radio)
			var interrupts atomic.Uint64
			claims, polls := 0, 0
			runtime := luna{"http://fixture", "fixture-token", &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/speech/next":
					polls++
					if polls == 1 || polls == 2 && tc.name == "claimed" {
						data, _ := json.Marshal(map[string]any{"phase": "recognition", "request_id": sampleRequest, "transcript": tc.phrase, "source": tc.source, "final": true})
						return response(200, string(data)), nil
					}
					cancel()
					return response(200, `{"phase":"idle"}`), nil
				case "/command/cancel":
					var data map[string]string
					if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&data) != nil || len(data) != 1 || data["request_id"] != sampleRequest {
						t.Fatal("wrong voice cancellation")
					}
					claims++
					return response(tc.status, ""), nil
				default:
					t.Fatal(r.URL)
					return nil, nil
				}
			})}}
			observeSpeech(ctx, runtime, &art.speechIdleUntil, &interrupts, art)
			if claims != tc.claims || (interrupts.Load() > 0) != tc.interrupted || (radio.claimed.Load() != nil) != (tc.claims == 1 && tc.status == 204) {
				t.Fatal("wrong command owner", claims, interrupts.Load())
			}
		})
	}
}
