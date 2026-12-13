package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A follower's stock queue still describes the 8-bit version. The native
// renderer (and therefore the Station 2 music palette) needs the full MP3.
func TestStation2GroupEdition(t *testing.T) {
	frame := make([]byte, 417)
	copy(frame, []byte{0xff, 0xfb, 0x90, 0})
	audio := bytes.Repeat(frame, 48)
	extra, _, err := parseCatalog([]byte(supplemental), true)
	if err != nil {
		t.Fatal(err)
	}
	const id = "50941920"
	for _, tc := range []struct {
		name       string
		offset     int64
		wantNative bool
	}{
		{"new selection", 0, true},
		{"resume", 175, true},
		{"changed revision", 0, false},
		{"changed file", 0, false},
		{"missing catalog", 0, false},
		{"untrusted URL", 0, false},
		{"PCM only", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "output")
			t.Setenv("TEST_RENDERER", marker)
			helper := filepath.Join(dir, "media")
			if err := os.WriteFile(helper, []byte(`#!/bin/sh
case "$1" in
 track)
  echo '{"state":"ready"}'
  read -r start || exit 1
  printf '{"state":"playing","position_ms":%s}\n' "$3"
  echo "$*" > "$TEST_RENDERER"
  echo '{"state":"ended","final":true}' ;;
 pcm)
  echo ready
  read -r start || exit 1
  echo "$*" > "$TEST_RENDERER"
  cat >/dev/null ;;
 *) exit 2 ;;
esac
`), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("LUNA_MEDIA_IO", helper)
			idx, err := parseIndex([]byte(sampleIndex))
			if err != nil {
				t.Fatal(err)
			}
			g := musicGroup{store: new(indexStore)}
			g.store.current.Store(&idx)
			var requests atomic.Int32
			g.client = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				requests.Add(1)
				if r.Method != "GET" || len(r.Header) > 0 || r.Body != nil {
					t.Errorf("unexpected request data")
				}
				switch r.URL.String() {
				case originalCatalog:
					if tc.name == "missing catalog" {
						return response(503, ""), nil
					}
					if tc.name == "untrusted URL" {
						return response(200, strings.Replace(supplemental, "Hazzz895", "other", 1)), nil
					}
					return response(200, supplemental), nil
				case extra[id].url:
					if tc.name == "changed revision" {
						t.Error("downloaded the wrong revision")
					}
					return response(200, string(audio)), nil
				default:
					t.Errorf("unexpected URL %s", r.URL)
					return response(404, ""), nil
				}
			})}
			prep := groupMessage{Op: "prepare", Revision: recordingRevision(extra[id]), ContentSHA: fmt.Sprintf("%x", sha256.Sum256(audio)), OffsetMS: tc.offset, DurationMS: 1253}
			if tc.name == "changed revision" {
				prep.Revision = strings.Repeat("a", 64)
			}
			if tc.name == "changed file" {
				prep.ContentSHA = strings.Repeat("b", 64)
			}
			cfg := testGroupTLS(t)
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			leader, peer := tls.Server(a, cfg), tls.Client(b, cfg)
			leader.SetDeadline(time.Now().Add(5 * time.Second))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			song := musicTrack{followerID: id, group: sessionFingerprint("edition"), state: "active", leader: "127.0.0.1"}
			stale := song
			stale.followerID = "134400321"
			p := fullPlayer{state: func() musicTrack { return stale }, art: new(nativeArtwork), interrupts: new(atomic.Uint64)}
			p.art.nativeMusic.Store(tc.name != "PCM only")
			done := make(chan error, 1)
			go func() { done <- g.receive(ctx, p, song, peer, 0, func() bool { return true }, stale) }()
			expect := func(op string) groupMessage {
				t.Helper()
				m, e := recvGroup(leader, op)
				if e != nil {
					t.Fatal(e)
				}
				return m
			}
			send := func(m groupMessage) {
				t.Helper()
				if e := sendGroup(leader, m); e != nil {
					t.Fatal(e)
				}
			}
			if m := expect("join"); m.Track != id {
				t.Fatal(m.Track)
			}
			send(prep)
			pcm := make([]byte, (prep.DurationMS-tc.offset)*bytesPerSecond/1000)
			if _, err := leader.Write(pcm[:groupPrefix]); err != nil {
				t.Fatal(err)
			}
			expect("ready")
			send(groupMessage{Op: "ping"})
			for range clockSamples {
				expect("clock")
				send(groupMessage{Op: "time", Time: time.Now().UnixNano()})
			}
			expect("armed")
			send(groupMessage{Op: "start", Time: time.Now().Add(500 * time.Millisecond).UnixNano()})
			if _, err := leader.Write(pcm[groupPrefix:]); err != nil {
				t.Fatal(err)
			}
			// The group route must stay live until the leader's EOF, even if the
			// simulated renderer has already consumed the MP3.
			lit := p.art.renderingNative.Load()
			shown := p.art.displayTrack()
			if err := leader.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			if m := expect("end"); m.Bytes != int64(len(pcm)) {
				t.Fatal(m.Bytes)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(marker)
			want := "pcm prepare"
			if tc.wantNative {
				want = fmt.Sprintf("track %s %d %d", id, tc.offset, prep.DurationMS)
			}
			if err != nil || strings.TrimSpace(string(got)) != want || lit != tc.wantNative || shown == nil || shown.id != id {
				t.Fatalf("renderer=%q, want %q; music layer=%v; art=%v; err=%v", got, want, lit, shown, err)
			}
			if p.art.renderingNative.Load() || p.art.displayTrack() != nil {
				t.Fatal("display still claimed after EOF")
			}
			if _, ok := idx[id]; ok || tc.name == "PCM only" && requests.Load() != 0 {
				t.Fatal("supplemental selection escaped native preparation")
			}
		})
	}
}
