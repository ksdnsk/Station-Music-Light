package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

var errGroupUnavailable = errors.New("selected group outputs unavailable")

const groupLog = "/data/quasar/daemons_logs/maind.log"
const groupPort = "18762"
const clockSamples = 5

// Native PAUSE delivery to Station 2 was observed 7.6 s after the leader.
const groupPauseWait = 20 * time.Second
const groupPrefix = 96000 // half a second of stereo S16LE at 48 kHz

type stoppedRecording struct {
	mark     groupBookmark
	revision string
}

type musicGroup struct {
	localVolume      volumeHistory
	stopped          atomic.Pointer[stoppedRecording]
	resumePolicy     groupResumePolicy
	previousStale    musicTrack
	store            *indexStore
	client           *http.Client
	use              sync.Mutex
	output           string   // resolved from firmware ABI by default
	Self             string   `json:"self"`
	Members          []string `json:"members"`
	tls              *tls.Config
	bookmark         groupBookmark
	previousFollower musicTrack // last group stream actually played on this member
	cached           *os.File
	cachedRecording  recording
	cachedDuration   time.Duration
}

func loadGroup() *musicGroup {
	dir := os.Getenv("LUNA_PLUGIN_STATE")
	if dir == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(dir, "group.json"))
	if os.IsNotExist(err) {
		return nil
	}
	var g musicGroup
	if err != nil || len(b) > 4096 || json.Unmarshal(b, &g) != nil || len(g.Members) < 2 || len(g.Members) > 12 || !slices.Contains(g.Members, g.Self) {
		log.Print("Full Music: invalid group configuration")
		return nil
	}
	seen := map[string]bool{}
	for _, s := range g.Members {
		ip, e := netip.ParseAddr(s)
		if e != nil || !ip.Is4() || !ip.IsPrivate() || seen[s] {
			log.Print("Full Music: invalid group address")
			return nil
		}
		seen[s] = true
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "group.crt"), filepath.Join(dir, "group.key"))
	if err != nil {
		log.Print("Full Music: group certificate unavailable")
		return nil
	}
	pem, err := os.ReadFile(filepath.Join(dir, "group.crt"))
	pool := x509.NewCertPool()
	if err != nil || !pool.AppendCertsFromPEM(pem) {
		return nil
	}
	g.tls = &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: pool, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert, ServerName: "full-music.local", MinVersion: tls.VersionTLS13}
	log.Printf("Full Music: group configured (%d stations)", len(g.Members))
	return &g
}
func (g *musicGroup) peer(host string) bool {
	return host != g.Self && slices.Contains(g.Members, host)
}

type groupMessage struct {
	VolumeRequest      string `json:",omitempty"` // one-way request digest, never a remote mixer level
	ContentSHA         string
	Op, Track, Session string
	Cover              string
	ClockSynced        bool
	Time, Bytes        int64
	SampleNS           int64 `json:",omitempty"` // leader clock when answering position
	OffsetMS, NativeMS int64
	QueueTrack         string `json:",omitempty"` // actual native stream being paused for a saved group
	DurationMS         int64
	Revision           string
}

// Length prefix separates small control records from lossless PCM on the same connection.
func sendGroup(w io.Writer, m groupMessage) error {
	b, e := json.Marshal(m)
	if e != nil {
		return e
	}
	buf := make([]byte, 4, len(b)+4)
	binary.BigEndian.PutUint32(buf, uint32(len(b)))
	_, e = w.Write(append(buf, b...))
	return e
}
func recvGroup(r io.Reader, op string) (groupMessage, error) {
	var m groupMessage
	var h [4]byte
	if _, e := io.ReadFull(r, h[:]); e != nil {
		return m, e
	}
	n := binary.BigEndian.Uint32(h[:])
	if n == 0 || n > 2048 {
		return m, errors.New("invalid group record")
	}
	b := make([]byte, n)
	_, e := io.ReadFull(r, b)
	if e != nil {
		return m, e
	}
	if json.Unmarshal(b, &m) != nil || (op != "" && m.Op != op) {
		return m, fmt.Errorf("expected group %s", op)
	}
	return m, nil
}

func (g *musicGroup) gather(ctx context.Context, p fullPlayer, t musicTrack) (peers []*tls.Conn, err error) {
	addr := &net.TCPAddr{IP: net.ParseIP(g.Self), Port: 18762}
	l, e := net.ListenTCP("tcp4", addr)
	if e != nil {
		return nil, e
	}
	defer l.Close()
	undo := context.AfterFunc(ctx, func() { l.Close() })
	defer undo()
	defer func() {
		if err != nil {
			for _, c := range peers {
				c.Close()
			}
		}
	}()
	seen := map[string]bool{}
	end := time.Now().Add(35 * time.Second)
	for len(peers) < len(g.Members)-1 {
		current := p.state()
		if current.id != t.id || current.group != t.group {
			return peers, errors.New("group selection changed")
		}
		if time.Now().After(end) {
			return peers, fmt.Errorf("only %d/%d group followers ready", len(peers), len(g.Members)-1)
		}
		l.SetDeadline(time.Now().Add(350 * time.Millisecond))
		raw, e := l.AcceptTCP()
		if e != nil {
			if n, ok := e.(net.Error); ok && n.Timeout() {
				continue
			}
			return peers, e
		}
		host := raw.RemoteAddr().(*net.TCPAddr).IP.String()
		if !g.peer(host) || seen[host] {
			raw.Close()
			continue
		}
		raw.SetWriteBuffer(65536)
		c := tls.Server(raw, g.tls)
		c.SetDeadline(time.Now().Add(2 * time.Second))
		m, e := recvGroup(c, "join")
		if e != nil || m.Track != t.id || m.Session != t.group {
			c.Close()
			continue
		}
		seen[host] = true
		peers = append(peers, c)
	}
	return peers, nil
}

func recordingDigest(f *os.File) string {
	if f == nil {
		return ""
	}
	info, err := f.Stat()
	if err != nil || info.Size() < 1024 || info.Size() > 32<<20 {
		return ""
	}
	h := sha256.New()
	if n, err := io.Copy(h, io.NewSectionReader(f, 0, info.Size())); err != nil || n != info.Size() {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (g *musicGroup) lead(ctx context.Context, p fullPlayer, t musicTrack, d *pcmDecoder, file *os.File, observed time.Time, duration time.Duration, valid func() bool) error {
	return g.leadPaused(ctx, p, t, d, file, observed, duration, valid, false, nil, nil)
}
func (g *musicGroup) leadPaused(ctx context.Context, p fullPlayer, t musicTrack, d *pcmDecoder, file *os.File, observed time.Time, duration time.Duration, valid func() bool, alreadyPaused bool, continuing *soloPlayback, returning *groupReturn) error {
	selected := t
	if returning != nil {
		selected = returning.selected
	}
	var peers []*tls.Conn
	var err error
	if returning != nil || g.bookmark.id == t.id {
		// After a stop the former members can still be releasing their
		// connections. Retry the reservation while this selection is current.
		end := time.Now().Add(4 * time.Second)
		for {
			peers = g.offerFor(ctx, t, selected.id)
			if peers != nil || (returning == nil && !g.bookmark.transferred && !alreadyPaused) || time.Now().After(end) || !waitFor(ctx, 180*time.Millisecond) {
				break
			}
			if current := p.state(); (!alreadyPaused && (current.id != selected.id || current.group != selected.group)) || (alreadyPaused && !valid()) {
				return nil
			}
		}
	}
	if peers != nil {
		log.Printf("Full Music: reserved %d group outputs before stock handoff", len(peers))
	}
	if peers == nil && (alreadyPaused || returning != nil) {
		return errGroupUnavailable
	}
	if peers == nil {
		peers, err = g.gather(ctx, p, t)
	}
	if err != nil {
		return err
	}
	// The native queue can accept next while its group output is paused. Only
	// the leader which actually started this group may restore that route.
	var started time.Time
	defer func() {
		if !started.IsZero() && ctx.Err() == nil {
			p.restoreNextRoute(ctx, groupLog, selected, started)
		}
	}()
	defer func() {
		for _, c := range peers {
			c.Close()
		}
	}()
	gen := p.interrupts.Load()
	requested := time.Now()
	ok := func() bool {
		current := p.state()
		return valid() && (alreadyPaused && current.quiet() || current.id == selected.id && current.group == selected.group) && p.interrupts.Load() == gen
	}
	before := func() bool { requested = time.Now(); return ok() }
	if !ok() {
		return nil
	}
	playGroup := func(session context.Context) error {
		if returning != nil && !returning.current() {
			return errMusicSuperseded
		}
		if d == nil {
			var openErr error
			d, openErr = openRecording(session, file)
			if openErr != nil {
				return openErr
			}
			defer d.close()
		}
		killDecode := context.AfterFunc(session, func() { _ = d.cmd.Process.Kill() })
		defer killDecode()
		undo := context.AfterFunc(session, func() {
			for _, c := range peers {
				abortGroup(c)
			}
		})
		defer undo()
		pos, source := handoffPosition(t.id, observed, requested)
		if source == "estimated" {
			pos += time.Duration(t.offsetMS) * time.Millisecond
		}
		mark := g.bookmark
		g.bookmark = groupBookmark{}
		nativeOffset := pos
		if returning != nil {
			pos, source = returning.saved.mark.offset, "stopped replacement"
			if returning.saved.mark.id == "" {
				source = "new voice selection"
			}
		} else {
			resumeAt := mark.resumeIntent(t, p.art, observed)
			pos, source = mark.handoff(t, resumeAt, time.Now(), pos, source)
		}
		var joinAt time.Time
		if origin := continuing.active(); origin != nil {
			candidate := time.Now().Add(4 * time.Second)
			if future := origin.position(candidate); future+time.Second < duration {
				pos, joinAt = future, candidate
			} else {
				continuing.stop()
			}
		}
		if pos < 0 || pos+time.Second >= duration {
			return errors.New("group playhead outside recording")
		}
		if _, err := io.CopyN(io.Discard, d.pcm, pos.Milliseconds()*bytesPerSecond/1000); err != nil {
			return err
		}
		prefix := make([]byte, groupPrefix)
		if _, err := io.ReadFull(d.pcm, prefix); err != nil {
			return err
		}
		digest := recordingDigest(file)
		for _, c := range peers {
			c.SetDeadline(time.Now().Add(groupPauseWait + 8*time.Second))
			if err := sendGroup(c, groupMessage{Op: "prepare", ContentSHA: digest, Revision: recordingRevision(g.cachedRecording), OffsetMS: pos.Milliseconds(), DurationMS: duration.Milliseconds()}); err != nil {
				return err
			}
			if _, err := c.Write(prefix); err != nil {
				return err
			}
		}
		var native *nativeSong
		if joinAt.IsZero() && p.art.nativeMusic.Load() && nativeMP3(file) {
			native, err = prepareNative(session, t, file, pos, duration)
			if native != nil {
				defer native.close()
			} else if session.Err() != nil {
				return session.Err()
			} else {
				log.Printf("Full Music: native group output unavailable, retaining PCM: %v", err)
			}
		}
		var pcm *groupPCM
		if joinAt.IsZero() && native == nil {
			pcm, err = prepareGroupPCM(session, g.output)
			if err != nil {
				return err
			}
			defer pcm.close()
		}
		synced := kernelClockSynced()
		// Each follower measures its offset to the leader immediately before start.
		for _, c := range peers {
			if _, err := recvGroup(c, "ready"); err != nil {
				return err
			}
			if err := sendGroup(c, groupMessage{Op: "ping"}); err != nil {
				return err
			}
			for range clockSamples {
				if _, err := recvGroup(c, "clock"); err != nil {
					return err
				}
				if err := sendGroup(c, groupMessage{Op: "time", Time: time.Now().UnixNano(), ClockSynced: synced}); err != nil {
					return err
				}
			}
			if _, err := recvGroup(c, "armed"); err != nil {
				return err
			}
		}
		start := time.Now().Add(800 * time.Millisecond)
		if !joinAt.IsZero() {
			// Old followers accept launches no more than two seconds ahead.
			if delay := time.Until(joinAt) - time.Second; delay > 0 && !waitFor(session, delay) {
				return session.Err()
			}
			if time.Until(joinAt) >= 300*time.Millisecond && continuing.active() != nil {
				start = joinAt
			} else {
				// A slow reservation or firmware preemption missed the live
				// timeline. Use the already prepared common offset on every peer.
				continuing.stop()
				joinAt = time.Time{}
				native, err = prepareNative(session, t, file, pos, duration)
				if err != nil {
					return err
				}
				defer native.close()
				start = time.Now().Add(800 * time.Millisecond)
			}
		}

		deadline := start.Add(duration - pos + 15*time.Second)
		outputs := make([]io.Writer, 0, len(peers))
		type result struct {
			n   int64
			err error
		}
		results := make(chan result, len(peers))
		play, stop := context.WithDeadline(session, deadline)
		defer stop()
		if returning != nil && !returning.current() {
			return errMusicSuperseded
		}
		for _, c := range peers {
			c.SetDeadline(deadline)
			if err := sendGroup(c, groupMessage{Op: "start", Time: start.UnixNano()}); err != nil {
				return err
			}
			outputs = append(outputs, groupWriter{c})
			go func(c *tls.Conn) {
				m, e := recvGroup(c, "end")
				if e != nil || m.Bytes <= 0 {
					if m.Op == "user-stop" {
						p.art.stopAt.Store(time.Now().UnixNano())
						p.interrupts.Add(1)
					}
					stop()
					if e == nil {
						e = errors.New("group member stopped")
					}
				}
				results <- result{m.Bytes, e}
			}(c)
		}
		started = time.Now()
		g.resumePolicy.source = musicTrack{}
		g.resumePolicy.sourceRevision = ""
		g.stopped.Store(nil)
		log.Printf("Full Music: group track %s: %d stations, offset %d ms (%s)", t.id, len(peers)+1, pos.Milliseconds(), source)
		// Do not make network delivery wait for the leader's hardware clock.
		ahead, writer, err := os.Pipe()
		if err != nil {
			return err
		}
		_, _ = unix.FcntlInt(writer.Fd(), unix.F_SETPIPE_SZ, 128<<10)
		defer ahead.Close()
		transfer := make(chan error, 1)
		go func() {
			_, e := io.Copy(io.MultiWriter(append(outputs, writer)...), d.pcm)
			// End the network stream when the last source frames have been
			// distributed. Waiting for the local hardware drain here makes
			// peers underrun while waiting to learn there is no more input.
			if e == nil {
				e = d.eof()
			}
			for _, c := range peers {
				if e != nil {
					abortGroup(c)
				} else if err := c.CloseWrite(); err != nil {
					e = err
				}
			}
			writer.Close()
			transfer <- e
		}()
		var n int64
		if !joinAt.IsZero() {
			p.art.renderingNative.Store(true)
			defer p.art.renderingNative.Store(false)
			p.art.promotionCover.Store(nil)
			log.Printf("Full Music: native music track continuing at group offset %d ms", pos.Milliseconds())
			n, err = consumeGroup(play, prefix, ahead, func() { ahead.Close() }, pos, duration, continuing.wait)
		} else if native != nil {
			p.art.renderingNative.Store(true)
			defer p.art.renderingNative.Store(false)
			p.art.promotionCover.Store(nil)
			n, err = native.groupPlay(play, start, prefix, ahead, func() { ahead.Close() }, pos, duration)
		} else {
			p.art.promotionCover.Store(nil)
			n, err = pcm.play(play, start, prefix, ahead)
		}
		ahead.Close()
		if err != nil {
			stop()
			_ = d.cmd.Process.Kill()
			for _, c := range peers {
				c.SetWriteDeadline(time.Now())
			}
		}
		if e := <-transfer; err == nil {
			err = e
		}
		if stopped := time.Unix(0, p.art.stopAt.Load()); !stopped.Before(start) && n > 0 && ctx.Err() == nil {
			offset := pos + min(stopped.Sub(start), pcmDuration(n))
			if offset+time.Second < duration {
				g.bookmark = groupBookmark{id: t.id, at: stopped, offset: offset, native: nativeOffset, session: t.group, cover: t.cover}
				g.stopped.Store(&stoppedRecording{mark: g.bookmark, revision: recordingRevision(g.cachedRecording)})
				log.Printf("Full Music: group stop at %d ms", offset.Milliseconds())
			}
		}
		if err != nil {
			return err
		}
		for range peers {
			select {
			case r := <-results:
				if r.err != nil {
					return r.err
				}
				if r.n != n {
					return errors.New("group byte count differs")
				}
			case <-play.Done():
				return play.Err()
			}
		}
		if delta := time.Duration(n)*time.Second/time.Duration(bytesPerSecond) - (duration - pos); delta.Abs() > 250*time.Millisecond {
			return errors.New("incomplete group recording")
		}
		log.Printf("Full Music: group track %s finished (%d bytes/member)", t.id, n)
		return nil
	}
	if alreadyPaused {
		return p.playPaused(ctx, t, gen, playGroup)
	}
	return p.takeOverSelection(ctx, selected, t, before, playGroup)
}

type groupWriter struct{ c *tls.Conn }

func (w groupWriter) Write(b []byte) (int, error) {
	w.c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return w.c.Write(b)
}
