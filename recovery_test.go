package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const soloIndex = `{"sources":[{"tracks":{"600000001000001":{"title":"Северный лёд","artists":[{"name":"Дуэт"}]}},"tracksStorages":[{"urlTemplate":"raw.githubusercontent.com/fcensor-data/FkCensorData_01/main/tracks/%%","trackIds":[600000001000001]}]}]}`
const supplemental = `{"sources":[{"supportedVersions":">0.0.0","tracksStorages":[{"urlTemplate":"raw.githubusercontent.com/Hazzz895/FckCensorData/refs/heads/main/tracks/%%","trackIds":[50941920]}]}]}`
const unavailableSong = `{"result":[{"id":"50941920","type":"music","title":"Подруга","artists":[{"name":"кис-кис"}],"available":false,"coverUri":"avatars.yandex.net/get-music-content/42/id/%%"}]}`

func TestRecoveryMatchesOnlyExactEditions(t *testing.T) {
	_, idx, err := parseCatalog([]byte(soloIndex), false)
	if err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]string{
		"Алиса, включи Подруга группы кис-кис!":        "50941920",
		"поставь трек кис кис Подруга":                 "50941920",
		"сыграй песню северный лед от дуэт пожалуйста": "600000001000001",
		"включи Подруга":                               "", "Включи Подруга от другой группы": "", "Поставь кис кис подруга ремикс": "",
		"включи кис кис подруга везде": "", "включи кис кис подруга на кухне": "", "включи кис кис Подруга live": "",
		"не включи кис-кис Подруга": "", "Алиса, продолжи везде": "", "кто поёт Подруга кис-кис": "",
	} {
		if got := idx.match(query).id; got != want {
			t.Errorf("%q: got %q want %q", query, got, want)
		}
	}
	var live songTitle
	if err := json.Unmarshal([]byte(`{"title":"Чайлдфри","artists":[{"name":"Noize MC"},{"name":"Монеточка"}],"version":"Live"}`), &live); err != nil {
		t.Fatal(err)
	}
	idx.add("51903028", live)
	if idx.match("включи Noize MC и Монеточка Чайлдфри Live").id != "51903028" {
		t.Fatal("explicit live duet not found")
	}
	for _, q := range []string{"включи Noize MC Чайлдфри", "включи чайл фри Нойз МС и Монеточка", "включи Noize MC чайлдфри инструментал"} {
		if idx.match(q).id != "" {
			t.Fatal(q)
		}
	}
	for _, id := range []string{"3", "4", "51903028"} {
		idx.add(id, live)
	}
	if idx.match("включи Монеточка Чайлдфри Live").id != "" {
		t.Fatal("duplicate names must remain ambiguous")
	}
}

func TestRecoverySources(t *testing.T) {
	for _, tc := range []struct {
		data     string
		original bool
	}{
		{supplemental, false}, {sampleIndex, true}, {strings.Replace(supplemental, "Hazzz895", "untrusted", 1), true},
		{strings.Replace(supplemental, ">0.0.0", ">=99.0.0", 1), true},
		{strings.Replace(supplemental, `"supportedVersions":">0.0.0",`, "", 1), false},
		{strings.Replace(supplemental, "tracks/%%", "tracks/%%/../file", 1), true},
	} {
		if _, _, err := parseCatalog([]byte(tc.data), tc.original); err == nil {
			t.Fatal("accepted foreign source", tc)
		}
	}
	_, names, err := parseCatalog([]byte(strings.Replace(soloIndex, "[600000001000001]", "[42]", 1)), false)
	if err != nil || names.match("включи Дуэт Северный лед").id != "" {
		t.Fatal("indexed metadata without a recording")
	}
}

func TestRecoveryChecksPublicMetadata(t *testing.T) {
	_, idx, _ := parseCatalog([]byte(sampleIndex), false)
	ref := idx.match("включи кис кис подруга")
	for _, change := range [][2]string{{`false`, `true`}, {`false`, `null`}, {`"50941920"`, `123`}, {`"music"`, `"podcast"`}, {`кис-кис`, `другая группа`}, {`"title":`, `"version":"Live","title":`}, {`"title":`, `"version":"инструментал","title":`}} {
		c := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://api.music.yandex.net/tracks/50941920" || r.Method != "GET" || r.Body != nil || r.Header.Get("Authorization") != "" || r.Header.Get("X-Luna-Token") != "" {
				t.Fatal("unexpected metadata request")
			}
			return response(200, strings.Replace(unavailableSong, change[0], change[1], 1)), nil
		})}
		if _, ok := verifySong(context.Background(), c, ref); ok {
			t.Fatal("accepted changed edition", change)
		}
	}
}

func TestRecoveryIdleGate(t *testing.T) {
	at := time.Now()
	art := new(nativeArtwork)
	req := &resumeRequest{at: at, song: songRef{id: "42"}}
	art.lastSpeech.Store(req)
	var gate recoveryGate
	quiet := musicTrack{state: "paused"}
	idle := func() bool { return true }
	if gate.ready(art, quiet, at.Add(2*time.Second), idle) != nil {
		t.Fatal("started during conversation")
	}
	art.speechIdleUntil.Store(at.Add(12 * time.Second).UnixNano())
	if gate.ready(art, quiet, at.Add(time.Second), idle) != nil || gate.ready(art, quiet, at.Add(2*time.Second), func() bool { return false }) != nil {
		t.Fatal("did not wait for Alice or PCM")
	}
	if gate.ready(art, quiet, at.Add(3*time.Second), idle) != req || gate.ready(art, quiet, at.Add(4*time.Second), idle) != nil {
		t.Fatal("not a single attempt")
	}
	for _, state := range []string{"active", "unknown", "airplay", "other"} {
		var block recoveryGate
		if block.ready(art, musicTrack{state: state}, at, idle) != nil || block.ready(art, quiet, at.Add(2*time.Second), idle) != nil {
			t.Fatal("resurrected request", state)
		}
	}
}

func TestRecoveryPlayer(t *testing.T) {
	for _, scenario := range []string{"original catalog", "primary wins", "virtual", "new title", "airplay", "audio failure", "output failure", "late owner"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			helper := filepath.Join(dir, "audio")
			marker := filepath.Join(dir, "played")
			t.Setenv("LUNA_MEDIA_IO", helper)
			t.Setenv("TEST_OUTPUT", marker)
			if scenario == "output failure" {
				t.Setenv("EXIT_STATUS", "1")
			}
			if err := os.WriteFile(helper, []byte(`#!/bin/sh
case "$1" in
decode) head -c 240744 /dev/zero;;
pcm-now) wc -c > "$TEST_OUTPUT"; exit "${EXIT_STATUS:-0}";;
*) exit 7;;
esac
`), 0700); err != nil {
				t.Fatal(err)
			}
			frame := make([]byte, 417)
			copy(frame, []byte{0xff, 0xfb, 0x90, 0})
			audio := string(bytes.Repeat(frame, 48))
			data, query := sampleIndex, "Алиса, включи кис-кис Подруга"
			if scenario == "primary wins" {
				data = strings.Replace(sampleIndex, "[42,", "[50941920,", 1)
			}
			if scenario == "virtual" {
				data, query = soloIndex, "включи Дуэт Северный лед"
			}
			_, names, err := parseCatalog([]byte(data), false)
			if err != nil {
				t.Fatal(err)
			}
			req := &resumeRequest{at: time.Now().Add(-2 * time.Second), song: names.match(query)}
			art := new(nativeArtwork)
			art.lastSpeech.Store(req)
			art.speechIdleUntil.Store(time.Now().Add(time.Minute).UnixNano())
			var playing atomic.Bool
			p := fullPlayer{art: art, interrupts: new(atomic.Uint64), state: func() musicTrack {
				if playing.Load() {
					return musicTrack{state: "airplay"}
				}
				return musicTrack{state: "paused"}
			}, command: func(context.Context, string, func() bool) error { t.Fatal("disturbed dormant queue"); return nil }}
			g := new(musicGroup)
			saved := &stoppedRecording{mark: groupBookmark{session: "group", id: "42", at: time.Now().Add(-time.Minute), offset: time.Minute}}
			g.stopped.Store(saved)
			reads, extra, metadata := 0, 0, 0
			c := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.String() {
				case catalogURL:
					return response(200, data), nil
				case "https://api.music.yandex.net/tracks/50941920":
					metadata++
					return response(200, unavailableSong), nil
				case originalCatalog:
					extra++
					return response(200, supplemental), nil
				case "https://raw.githubusercontent.com/Hazzz895/FckCensorData/refs/heads/main/tracks/50941920", "https://raw.githubusercontent.com/fcensor-data/FkCensorData_01/refs/heads/main/tracks/50941920", "https://raw.githubusercontent.com/fcensor-data/FkCensorData_01/main/tracks/600000001000001":
					reads++
					switch scenario {
					case "new title":
						art.lastSpeech.Store(&resumeRequest{at: time.Now()})
					case "airplay":
						playing.Store(true)
					case "audio failure":
						return response(404, ""), nil
					}
					return response(200, audio), nil
				default:
					t.Fatal("unexpected HTTP request", r.URL)
					return nil, nil
				}
			})}
			err = p.recoverSong(context.Background(), c, new(indexStore), g, req, func() bool { return scenario != "late owner" || reads == 0 })
			if (err != nil) != (scenario == "audio failure" || scenario == "output failure") {
				t.Fatal(err)
			}
			if reads != 1 || (extra == 1) != (scenario != "primary wins" && scenario != "virtual") || (metadata == 1) != (scenario != "virtual") {
				t.Fatal(reads, extra, metadata)
			}
			b, e := os.ReadFile(marker)
			want := scenario == "original catalog" || scenario == "primary wins" || scenario == "virtual" || scenario == "output failure"
			if (e == nil) != want || (want && strings.TrimSpace(string(b)) != "240744") {
				t.Fatal("wrong PCM or started stale request", string(b), e)
			}
			if g.stopped.Load() != saved || g.resumePolicy.localChoice.IsZero() == want || art.replacement.Load() != nil {
				t.Fatal("lost group bookmark or leaked playback")
			}
		})
	}
}

func TestRecoverySpeechEvents(t *testing.T) {
	_, names, err := parseCatalog([]byte(sampleIndex), false)
	if err != nil {
		t.Fatal(err)
	}
	var store indexStore
	store.names.Store(&names)
	art := new(nativeArtwork)
	art.library.Store(&store)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	type frame map[string]any
	next := make(chan chan frame)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/speech/next" {
			t.Error("unexpected action")
			return
		}
		ch := make(chan frame, 1)
		select {
		case next <- ch:
		case <-ctx.Done():
			return
		}
		select {
		case event := <-ch:
			json.NewEncoder(w).Encode(event)
		case <-ctx.Done():
		}
	}))
	done := make(chan struct{})
	go func() {
		defer close(done)
		observeSpeech(ctx, luna{server.URL, "test", server.Client()}, &art.speechIdleUntil, new(atomic.Uint64), art)
	}()
	defer func() { cancel(); <-done; server.Close() }()
	receive := func() chan frame {
		select {
		case ch := <-next:
			return ch
		case <-ctx.Done():
			t.Fatal("no speech event")
			return nil
		}
	}
	ch := receive()
	send := func(final, initial bool, source, id, phrase string) *resumeRequest {
		ch <- frame{"phase": "recognition", "final": final, "initial_snapshot": initial, "source": source, "request_id": id, "transcript": phrase}
		ch = receive()
		return art.lastSpeech.Load()
	}
	phrase := "Алиса, включи Подруга группы кис-кис"
	if send(true, true, "", sampleRequest, phrase) != nil || send(false, false, "", sampleRequest, phrase) != nil {
		t.Fatal("accepted old or partial phrase")
	}
	if send(true, false, "command", "", phrase).song.id != "" {
		t.Fatal("accepted shortcut")
	}
	req := send(true, false, "", sampleRequest, phrase)
	if req.song.id != "50941920" || req.play || send(true, false, "", sampleRequest, phrase) != req {
		t.Fatal("lost or repeated request")
	}
	if req := send(true, false, "", sampleOther, "продолжи везде"); !req.everywhere || !req.play || req.song.id != "" {
		t.Fatal("title stole group resume")
	}
}
