package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func exampleTitle(title, version string, artists ...string) songTitle {
	s := songTitle{Title: title, Version: version}
	for _, a := range artists {
		s.Artists = append(s.Artists, struct{ Name string }{a})
	}
	return s
}

func TestPreferredStudioEdition(t *testing.T) {
	_, names, err := parseCatalog([]byte(soloIndex), false)
	if err != nil {
		t.Fatal(err)
	}
	alt := exampleTitle("подруга", "8-bit", "кис-кис")
	for _, q := range []string{"Включи кис кис подруга", "Включи группу кис кис песня подруга", "Алиса включи полную версию Подруга группы кис-кис", "включи подругу", "включи песню группы кис-кис Подруга", "поставь трек Подруга от кис-кис", "сыграй Подруга кис кис без цензуры", "включи кис кис подруга везде", "включи везде группу кис кис песню подруга"} {
		req := names.preferred(q, "proof")
		if req == nil {
			t.Fatal(q)
		}
		e, ok := req.choose("134400321", alt, trackIndex{})
		if !ok || e.id != "50941920" || req.everywhere != strings.Contains(q, "везде") {
			t.Fatal(q, e)
		}
	}
	if names.match("Включи группу кис кис песня подруга").id != "50941920" {
		t.Fatal("idle recovery lost")
	}
	for _, q := range []string{"включи 8-bit кис кис подруга", "включи кис кис подруга 8 бит", "включи Подруга кис кис live", "поставь песню кис кис подруга на кухне", "включи Подруга от другого исполнителя", "кис кис подруга", "продолжи везде", "сделай громче", "включи инструментал кис кис Подруга", "включи ремикс кис кис подруга", "поставь альбом Подруга"} {
		if r := names.preferred(q, "proof"); r != nil {
			t.Fatal("intercepted explicit intent", q)
		}
	}
	r := names.preferred("Включи подругу", "proof")
	for _, other := range []songTitle{exampleTitle("Подруга", "", "кис-кис"), exampleTitle("Подруга", "instrumental", "не тот исполнитель"), exampleTitle("Подруга", "Live"), exampleTitle("Подруга детства", "Live", "кис кис"), exampleTitle("Подруга", "feat. DJ", "кис-кис"), exampleTitle("Подруга", "Original Mix", "кис-кис")} {
		if _, ok := r.choose("77", other, trackIndex{}); ok {
			t.Fatal("claimed unrelated song", other)
		}
	}
	for _, v := range []string{"Instrumental", "Live 2025", "Концертная версия", "8 bit", "караоке", "Radio Edit", "DJ Remix", "Slowed + Reverb", "Clean", "Акустическая версия", "минусовка", "demo", "sped up", "Short Version"} {
		req := names.preferred("включи Дуэт Северный лёд", "proof")
		for _, s := range []songTitle{exampleTitle("Северный лед", v, "Дуэт"), exampleTitle("Северный лёд ("+v+")", "", "дуэт")} {
			e, ok := req.choose("88", s, trackIndex{"600000001000001": {url: "file"}})
			if !ok || e.id != "600000001000001" {
				t.Fatal(v, e)
			}
			if _, ok := req.choose("88", s, trackIndex{}); ok {
				t.Fatal("used a removed recording")
			}
		}
	}
}

func TestPreferredCatalogRelease(t *testing.T) {
	idx := newRecoveryIndex()
	q := idx.preferred("Алиса включи Мама я люблю от Anacondaz", "")
	if q == nil {
		t.Fatal("no regular catalog candidate")
	}
	if idx.match("включи Anacondaz Мама я люблю").id != "" {
		t.Fatal("regular track on idle queue")
	}
	song := exampleTitle("Мама, я люблю", "Instrumental", "Anacondaz")
	e, ok := q.choose("77", song, trackIndex{"25319594": {url: "primary"}})
	if !ok || e.id != "25319594" {
		t.Fatal("regular original missing", e)
	}
}

func routeEvent(at time.Time, kind, request string) string {
	handler := "AliceCapability"
	if strings.HasPrefix(kind, "audio_play") {
		handler = "AudioPlayerCapability"
	}
	return fmt.Sprintf("[1:2] [%s] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (xx00112233)%s via %s, vins=%s, ...\n", at.UTC().Format("2006-01-02 15:04:05.000"), kind, handler, request)
}
func TestEditionRoutes(t *testing.T) {
	// Relative offsets from the second request observed on Mini 2.
	at := time.Now().UTC().Truncate(time.Millisecond)
	now := at.Add(4500 * time.Millisecond)
	listen := routeEvent(at.Add(-3739*time.Millisecond), "listen.VOICE_INPUT", sampleRequest)
	play := routeEvent(at.Add(3890*time.Millisecond), "audio_play.activation", sampleRequest)
	for _, tc := range []struct {
		name, prior, current, id string
		ok                       bool
	}{
		{"rotation", listen, play, sampleRequest, true},
		{"long reply", "", listen + strings.Repeat("non-event\n", 12000) + play, sampleRequest, true}, {"no Luna ID", listen, play, "", true},
		{"missing listen", "", play, sampleRequest, false}, {"missing answer", listen, "", sampleRequest, false},
		{"different Luna request", listen, play, sampleOther, false}, {"unrelated answer", listen, strings.Replace(play, sampleRequest, sampleOther, 1), sampleRequest, false},
		{"new voice", listen, play + routeEvent(at.Add(4*time.Second), "listen.VOICE_INPUT", sampleOther), sampleRequest, false},
		{"new text", listen, play + routeEvent(at.Add(4*time.Second), "alice_request.TEXT_INPUT", sampleOther), sampleRequest, false},
		{"old song", listen, routeEvent(at.Add(-time.Second), "audio_play.activation", sampleRequest), sampleRequest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "maind.log")
			if err := os.WriteFile(path+".1", []byte(tc.prior), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.current), 0600); err != nil {
				t.Fatal(err)
			}
			var g editionGate
			if g.bound(path, &resumeRequest{at: at, edition: &editionRequest{digest: sessionFingerprint(tc.id)}}, now) != tc.ok {
				t.Fatal("wrong owner")
			}
		})
	}
}

func TestEditionHandoff(t *testing.T) {
	for _, tc := range []string{"normal", "second phrasing", "same ID new input", "new track", "stop", "airplay", "route changed", "changed credits", "changed original", "missing file", "bad file", "player failed", "explicit 8-bit", "group without request", "seek", "solo resume", "new title with bookmark", "changed revision", "group", "group resume", "radio", "radio stopped during decode", "radio decoder EOF", "radio other stream", "radio before pause", "radio other request", "radio no artist", "radio changed", "radio explicit", "two quieter commands", "unrelated volume route"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			helper := filepath.Join(dir, "audio")
			marker := filepath.Join(dir, "output")
			t.Setenv("LUNA_MEDIA_IO", helper)
			t.Setenv("TEST_OUTPUT", marker)
			if tc == "player failed" {
				t.Setenv("EXIT_STATUS", "1")
			}
			if tc == "radio stopped during decode" || tc == "radio decoder EOF" {
				t.Setenv("TEST_DECODER", tc)
			}
			if err := os.WriteFile(helper, []byte(`#!/bin/sh
case "$1" in
decode) case "$TEST_DECODER" in
    "radio stopped during decode") touch "$TEST_OUTPUT.preparing"; exec sleep 5;;
    "radio decoder EOF") exit 1;;
esac
head -c 240744 /dev/zero;;
pcm-now) wc -c > "$TEST_OUTPUT"; exit "${EXIT_STATUS:-0}";;
pcm) echo ready; read -r start || exit 1; wc -c > "$TEST_OUTPUT.$$";;
*) exit 7;;
esac
`), 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "maind.log")
			at := time.Now().Add(-4500 * time.Millisecond)
			events := routeEvent(at.Add(-3739*time.Millisecond), "listen.VOICE_INPUT", sampleRequest) + routeEvent(at.Add(3890*time.Millisecond), "audio_play.activation", sampleRequest)
			radio := strings.HasPrefix(tc, "radio")
			if radio {
				id := sampleRequest
				if tc == "radio other request" {
					id = sampleOther
				}
				events += radioStarted(at.Add(3892*time.Millisecond), id, "kis_fm")
			}
			if err := os.WriteFile(path, []byte(events), 0600); err != nil {
				t.Fatal(err)
			}
			phrase := "Включи кис кис подруга"
			if tc == "second phrasing" {
				phrase = "Включи группу кис кис песня подруга"
			}
			if tc == "radio no artist" {
				phrase = "Включи Подругу"
			}
			if tc == "radio explicit" {
				phrase = "Включи радио кис фм"
			}
			grouped := tc == "group" || tc == "group resume"
			if grouped {
				phrase += " везде"
			}
			if tc == "explicit 8-bit" {
				phrase += " 8-bit"
			}
			_, names, _ := parseCatalog([]byte(sampleIndex), false)
			art := new(nativeArtwork)
			art.lastSpeech.Store(&resumeRequest{at: at, song: names.match(phrase), edition: names.preferred(phrase, sessionFingerprint(sampleRequest))})
			art.speechIdleUntil.Store(time.Now().Add(10 * time.Second).UnixNano())
			native := musicTrack{state: "active", id: "134400321"}
			if radio {
				native = radioSnapshot("Radio", "kis_fm", false)
				if tc == "radio other stream" {
					native = radioSnapshot("Music", "other_fm", false)
				}
			}
			if grouped {
				native.group = sessionFingerprint("selected group")
			}
			if tc == "group without request" {
				native.group = "group"
			}
			if tc == "seek" {
				native.offsetMS = 34000
			}
			var state atomic.Pointer[musicTrack]
			state.Store(&native)
			commands := []string{}
			p := fullPlayer{art: art, interrupts: new(atomic.Uint64), state: func() musicTrack {
				if tc == "radio stopped during decode" {
					if _, err := os.Stat(marker + ".preparing"); err == nil {
						return musicTrack{state: "empty"}
					}
				}
				return *state.Load()
			}, command: func(_ context.Context, word string, allowed func() bool) error {
				if tc == "radio before pause" && word == "пауза" {
					other := radioSnapshot("Radio", "other_fm", false)
					state.Store(&other)
				}
				if tc == "same ID new input" && word == "пауза" {
					if err := os.WriteFile(path, []byte(events+routeEvent(time.Now(), "listen.VOICE_INPUT", sampleOther)), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if !allowed() {
					return errMusicSuperseded
				}
				commands = append(commands, word)
				if word == "пауза" {
					if radio {
						paused := radioSnapshot("Radio", "kis_fm", true)
						state.Store(&paused)
						final := fmt.Sprintf("[1:2] [%s] [media] [info] [media_stats.cpp:258] event=track_finished, payload={}\n", time.Now().UTC().Format("2006-01-02 15:04:05.000"))
						if err := os.WriteFile(path, []byte(events+final), 0600); err != nil {
							t.Fatal(err)
						}
					} else {
						state.Store(&musicTrack{state: "paused"})
					}
				}
				return nil
			}}
			c := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.String() {
				case catalogURL:
					return response(200, sampleIndex), nil
				case "https://api.music.yandex.net/tracks/134400321":
					title := `{"result":[{"id":"134400321","type":"music","title":"подруга","artists":[{"name":"кис-кис"}],"available":true,"version":"8-bit"}]}`
					if tc == "changed credits" {
						title = strings.Replace(title, "кис-кис", "other", 1)
					}
					return response(200, title), nil
				case "https://api.music.yandex.net/tracks/50941920":
					if tc == "changed original" {
						return response(200, strings.Replace(unavailableSong, `"title":`, `"version":"Live","title":`, 1)), nil
					}
					return response(200, unavailableSong), nil
				case originalCatalog:
					return response(200, supplemental), nil
				case "https://raw.githubusercontent.com/Hazzz895/FckCensorData/refs/heads/main/tracks/50941920":
					switch tc {
					case "radio changed":
						other := radioSnapshot("Radio", "other_fm", false)
						state.Store(&other)
					case "two quieter commands", "unrelated volume route":
						stamp := time.Now().Add(-500 * time.Millisecond)
						id := sampleOther
						if tc == "unrelated volume route" {
							id = sampleRequest
						}
						events += routeEvent(stamp, "alice_request.TEXT_INPUT", sampleOther) + volumeAnswer(stamp.Add(214*time.Millisecond), id, "sound_quiter.command")
						if tc == "two quieter commands" {
							const last = "00000000-0000-0000-0000-000000000033"
							events += routeEvent(stamp.Add(260*time.Millisecond), "alice_request.TEXT_INPUT", last) + volumeAnswer(stamp.Add(451*time.Millisecond), last, "sound_quiter.command")
						}
						if err := os.WriteFile(path, []byte(events), 0600); err != nil {
							t.Fatal(err)
						}
					case "new track":
						state.Store(&musicTrack{state: "active", id: "88"})
					case "route changed":
						state.Store(&musicTrack{state: "active", id: native.id, group: "other"})
					case "stop":
						p.interrupts.Add(1)
					case "airplay":
						state.Store(&musicTrack{state: "airplay"})
					case "missing file":
						return response(404, ""), nil
					case "bad file":
						return response(200, "bad"), nil
					}
					frame := make([]byte, 417)
					copy(frame, []byte{0xff, 0xfb, 0x90, 0})
					return response(200, string(bytes.Repeat(frame, 48))), nil
				default:
					t.Fatal("unexpected request", r.URL)
					return nil, nil
				}
			})}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			store := new(indexStore)
			g := &musicGroup{client: c, store: store}
			defer g.forgetRecording()
			var peer <-chan error
			if grouped {
				peer = reserveEditionPeer(t, ctx, g, native, p.state)
			}
			// Deliberately give the stock player a different position. Only a
			// resume may seek into the full song, even on a repeated request.
			resume := tc == "solo resume" || tc == "changed revision" || tc == "group resume"
			if resume || tc == "new title with bookmark" {
				mark := groupBookmark{id: "50941920", queueID: native.id, at: at.Add(-time.Minute), offset: 175 * time.Millisecond, solo: !grouped}
				rec := recording{url: "https://raw.githubusercontent.com/Hazzz895/FckCensorData/refs/heads/main/tracks/50941920"}
				if tc == "changed revision" {
					rec.url += "?v=1"
				}
				if grouped {
					mark.session = sessionFingerprint("old group")
					g.stopped.Store(&stoppedRecording{mark, recordingRevision(rec)})
				}
				g.bookmark, g.cachedRecording = mark, rec
				if resume {
					native.offsetMS = 707
					art.lastSpeech.Store(&resumeRequest{at: time.Now().Add(-time.Second), play: true, everywhere: grouped})
				}
			}
			var gate editionGate
			var err error
			switch {
			case tc == "group resume":
				_, err = g.handleResume(ctx, p, native, path, time.Now())
			case resume:
				_, err = g.resumeEdition(ctx, p, c, store, native, path)
			default:
				_, err = gate.try(ctx, p, c, store, g, native, path)
			}
			if grouped {
				if err != nil {
					t.Fatal(err)
				}
				select {
				case e := <-peer:
					if e != nil {
						t.Fatal(e)
					}
				case <-ctx.Done():
					t.Fatal("group receiver timed out")
				}
			}
			want := []string{}
			switch tc {
			case "radio":
				want = []string{"пауза"}
			case "normal", "second phrasing", "two quieter commands", "solo resume", "new title with bookmark", "group", "group resume":
				want = []string{"пауза", "дальше"}
			case "player failed":
				want = []string{"пауза", "продолжи"}
			}
			if !slices.Equal(commands, want) {
				t.Fatalf("commands=%v want=%v err=%v", commands, want, err)
			}
			if tc == "radio stopped during decode" || tc == "radio decoder EOF" {
				if !gate.claimed.After(at) {
					t.Fatal("did not prepare replacement")
				}
				if tc == "radio stopped during decode" {
					if _, e := os.Stat(marker + ".preparing"); e != nil {
						t.Fatal(e)
					}
				} else if err == nil || !strings.Contains(err.Error(), "cannot decode replacement: EOF") {
					t.Fatal("real EOF was masked", err)
				}
			}
			if (err != nil) != (tc == "radio decoder EOF" || tc == "missing file" || tc == "bad file" || tc == "player failed") {
				t.Fatal(err)
			}
			files := []string{marker}
			if grouped {
				files, err = filepath.Glob(marker + ".*")
				if err != nil || len(files) != 2 {
					t.Fatal("missing group output", files, err)
				}
			}
			wantBytes := int64(240744)
			if resume {
				wantBytes -= 175 * bytesPerSecond / 1000
			}
			for _, file := range files {
				out, readErr := os.ReadFile(file)
				if (len(want) > 0) != (readErr == nil) || (readErr == nil && strings.TrimSpace(string(out)) != fmt.Sprint(wantBytes)) {
					t.Fatalf("wrong playback %q %v, want %d", out, readErr, wantBytes)
				}
			}
			if art.replacement.Load() != nil {
				t.Fatal("leaked replacement")
			}
		})
	}
}

// Exercise the real offer/prepare/clock/PCM path with an injected idle probe.
// A follower must reserve the original while still playing the 8-bit queue.
func reserveEditionPeer(t *testing.T, ctx context.Context, g *musicGroup, native musicTrack, state func() musicTrack) <-chan error {
	t.Helper()
	g.Members = []string{"127.0.0.121", "127.0.0.122"}
	g.Self = g.Members[0]
	g.tls = testGroupTLS(t)
	peer := musicGroup{Self: g.Members[1], Members: g.Members, tls: g.tls}
	listener, err := tls.Listen("tcp4", net.JoinHostPort(peer.Self, offerPort), peer.tls)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	result := make(chan error, 1)
	go func() {
		c, err := listener.Accept()
		if err != nil {
			result <- err
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(4 * time.Second))
		offer, err := recvGroup(c, "offer")
		if err != nil {
			result <- err
			return
		}
		if offer.Track != "50941920" || offer.QueueTrack != "134400321" || offer.Session != native.group || state().quiet() {
			result <- fmt.Errorf("invalid group reservation: %v", offer)
			return
		}
		stale := musicTrack{state: "active", followerID: offer.QueueTrack, leader: g.Self, group: offer.Session}
		song := stale
		song.followerID = offer.Track
		fp := fullPlayer{art: new(nativeArtwork), interrupts: new(atomic.Uint64), state: func() musicTrack { return stale }}
		result <- peer.receive(ctx, fp, song, c.(*tls.Conn), 0, func() bool { return state().quiet() }, stale)
	}()
	return result
}

func radioSnapshot(screen, id string, pause bool) musicTrack {
	data := []byte(fmt.Sprintf(`{"screen_type":%q,"stream":{"id":%q},"set_pause":%t}`, screen, id, pause))
	return parseMusicTrack(wrapField(1, wrapField(2, wrapField(6, data))))
}
func radioStarted(at time.Time, request, id string) string {
	return fmt.Sprintf("[1806:1834] [%s] [media] [info] [media_stats.cpp:191] event=track_start, payload={\"analyticsContextName\":\"radio\",\"id\":%q,\"requestId\":%q}\n", at.UTC().Format("2006-01-02 15:04:05.000"), id, request)
}
func volumeAnswer(at time.Time, id, action string) string {
	return fmt.Sprintf("[1806:1834] [%s] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (id)%s via VolumeCapability, vins=%s\n", at.UTC().Format("2006-01-02 15:04:05.000"), action, id)
}
func TestEditionPendingVolume(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Millisecond).Add(-10 * time.Second)
	play := at.Add(4164 * time.Millisecond)
	req := &resumeRequest{at: at, edition: &editionRequest{digest: sessionFingerprint(sampleRequest)}}
	events := routeEvent(at.Add(-3263*time.Millisecond), "listen.VOICE_INPUT", sampleRequest) + routeEvent(play, "audio_play.activation", sampleRequest)
	path := filepath.Join(t.TempDir(), "maind.log")
	var gate editionGate
	check := func(ms int, part string, want bool) {
		t.Helper()
		events += part
		if err := os.WriteFile(path, []byte(events), 0600); err != nil {
			t.Fatal(err)
		}
		if actual := gate.bound(path, req, play.Add(time.Duration(ms)*time.Millisecond)); actual != want {
			t.Fatalf("at %dms got %t", ms, actual)
		}
	}
	check(1000, "", true)
	for i, ms := range []int{1525, 2771} {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1)
		stamp := play.Add(time.Duration(ms) * time.Millisecond)
		check(ms, routeEvent(stamp, "alice_request.TEXT_INPUT", id), false)
		delay := []int{214, 191}[i]
		check(ms+delay, volumeAnswer(stamp.Add(time.Duration(delay)*time.Millisecond), id, "sound_quiter.command"), true)
	}
	check(3000, routeEvent(play.Add(3*time.Second), "listen.VOICE_INPUT", sampleOther), false)
	check(4700, volumeAnswer(play.Add(4700*time.Millisecond), sampleOther, "sound_set_level.activation"), true)
	check(4800, routeEvent(play.Add(4800*time.Millisecond), "listen.VOICE_INPUT", sampleOther), false)
	check(4900, routeEvent(play.Add(4900*time.Millisecond), "audio_play.activation", sampleOther), false)
	next := &resumeRequest{at: play.Add(4850 * time.Millisecond), edition: &editionRequest{digest: sessionFingerprint(sampleOther)}}
	if !gate.bound(path, next, time.Now()) {
		t.Fatal("new title lost during previous handoff")
	}
}
