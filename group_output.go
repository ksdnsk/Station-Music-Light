package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type groupPCM struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	cancel context.CancelFunc
}

// Open ALSA before the clock exchange: both loading a cold executable and
// negotiating the firmware PCM can take longer than the entire launch lead.
func prepareGroupPCM(parent context.Context, output string) (*groupPCM, error) {
	if output == "" {
		output = mediaTool()
		if output == "" {
			return nil, errors.New("Luna clocked PCM unavailable")
		}
	}
	ctx, cancel := context.WithCancel(parent)
	cmd := exec.CommandContext(ctx, output, "pcm", "prepare")
	cmd.Stderr = log.Writer()
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = time.Second
	input, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	ready, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		cancel()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		input.Close()
		ready.Close()
		cancel()
		return nil, err
	}
	s := &groupPCM{cmd, input, cancel}
	timer := time.AfterFunc(8*time.Second, cancel)
	var reply [6]byte
	_, err = io.ReadFull(ready, reply[:])
	timely := timer.Stop()
	ready.Close()
	if err != nil || !timely || string(reply[:]) != "ready\n" || ctx.Err() != nil {
		s.close()
		return nil, errors.New("Luna did not prepare group PCM")
	}
	return s, nil
}

func (s *groupPCM) close() {
	s.cancel()
	s.input.Close()
	if s.cmd.ProcessState == nil {
		_ = s.cmd.Wait()
	}
}

func (s *groupPCM) play(ctx context.Context, start time.Time, prefix []byte, stream io.Reader) (int64, error) {
	undo := context.AfterFunc(ctx, s.cancel)
	defer undo()
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0, err
	}
	if _, err := fmt.Fprintln(s.input, ts.Nano()+time.Until(start).Nanoseconds()); err != nil {
		return 0, err
	}
	reader := io.MultiReader(bytes.NewReader(prefix), stream)
	h := sha256.New()
	n, err := io.CopyN(io.MultiWriter(s.input, h), reader, bytesPerSecond)
	if err == nil {
		log.Printf("Full Music: group first second source PCM: %x", h.Sum(nil))
		var rest int64
		rest, err = io.Copy(s.input, reader)
		n += rest
	}
	if err != nil {
		s.cancel()
	}
	s.input.Close()
	exit := s.cmd.Wait()
	if err != nil {
		return n, err
	}
	return n, exit
}

// Read the kernel clock discipline status without setting any time parameters.
func kernelClockSynced() bool {
	var clock unix.Timex
	status, err := unix.Adjtimex(&clock)
	return err == nil && status != 5 && clock.Status&0x0040 == 0
} // TIME_ERROR, STA_UNSYNC

func groupQuiet() bool {
	b, e := os.ReadFile("/proc/asound/card0/pcm0p/sub0/status")
	return e == nil && (bytes.HasPrefix(b, []byte("state: PREPARED\n")) || bytes.HasPrefix(b, []byte("closed\n")) || bytes.HasPrefix(b, []byte("state: SETUP\n")))
}

func (g *musicGroup) follow(ctx context.Context, p fullPlayer, t musicTrack) {
	dial := tls.Dialer{NetDialer: &net.Dialer{Timeout: 500 * time.Millisecond, LocalAddr: &net.TCPAddr{IP: net.ParseIP(g.Self)}}, Config: g.tls}
	raw, err := dial.DialContext(ctx, "tcp4", net.JoinHostPort(t.leader, groupPort))
	if err != nil {
		return
	}
	c := raw.(*tls.Conn)
	defer c.Close()
	if !g.use.TryLock() {
		return
	}
	defer g.use.Unlock()
	undo := context.AfterFunc(ctx, func() { c.Close() })
	defer undo()
	gen := p.interrupts.Load()
	if err = g.receive(ctx, p, t, c, gen, groupQuiet, musicTrack{}); err != nil && ctx.Err() == nil {
		log.Printf("Full Music: group follower %s: %v", t.followerID, err)
	}
}

// Station 2 needs the same file as the leader to run its music renderer.
// A supplemental lookup and the MP3 share the normal download budget:
// the group is already waiting for this output to become ready.
func (g *musicGroup) followerFile(ctx context.Context, id string, prep groupMessage) (*os.File, error) {
	index := g.store.current.Load()
	if index == nil || len(prep.Revision) != 64 {
		return nil, errors.New("missing catalog or revision")
	}
	lookup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rec := pinnedRecording(lookup, g.client, *index, id)
	if rec.url == "" || recordingRevision(rec) != prep.Revision {
		return nil, errors.New("recording revision unavailable")
	}
	f := g.cached
	if f == nil || g.cachedRecording != rec {
		if g.client == nil {
			return nil, errors.New("no recording client")
		}
		var err error
		f, err = downloadRecording(lookup, g.client, rec)
		if err != nil {
			return nil, errors.New("recording download failed")
		}
	}
	if recordingDigest(f) != prep.ContentSHA || !nativeMP3(f) {
		if f != g.cached {
			f.Close()
		}
		return nil, errors.New("unverified or unsupported recording")
	}
	return f, nil
}

func (g *musicGroup) receive(ctx context.Context, p fullPlayer, t musicTrack, c *tls.Conn, gen uint64, quiet func() bool, stale musicTrack) error {
	c.SetDeadline(time.Now().Add(48 * time.Second))
	if err := sendGroup(c, groupMessage{Op: "join", Track: t.followerID, Session: t.group}); err != nil {
		return err
	}
	prep, err := recvGroup(c, "prepare")
	if err != nil {
		return err
	}
	prefix := make([]byte, groupPrefix)
	if _, err := io.ReadFull(c, prefix); err != nil {
		return err
	}
	same := func() bool {
		cur := p.state()
		return cur.quiet() || (stale.followerID != "" && cur == stale) || (cur.followerID == t.followerID && cur.group == t.group && cur.leader == t.leader)
	}
	end := time.Now().Add(groupPauseWait)
	for !quiet() {
		if time.Now().After(end) || !same() || !waitFor(ctx, 40*time.Millisecond) {
			return errors.New("native follower did not pause")
		}
	}
	if !same() || p.interrupts.Load() != gen {
		return errors.New("follower selection changed")
	}
	var native *nativeSong
	pos, duration := time.Duration(prep.OffsetMS)*time.Millisecond, time.Duration(prep.DurationMS)*time.Millisecond
	if p.art.nativeMusic.Load() && len(prep.ContentSHA) == 64 && g.store != nil {
		if prep.DurationMS <= 0 || prep.DurationMS > 20*60*1000 || prep.OffsetMS < 0 || prep.OffsetMS >= prep.DurationMS {
			return errors.New("invalid native group position")
		}
		f, prepareErr := g.followerFile(ctx, t.followerID, prep)
		if f != nil {
			if f != g.cached {
				defer f.Close()
			}
			// A slow catalog request must not prepare a player over a new source.
			if ctx.Err() != nil || !same() || p.interrupts.Load() != gen || !quiet() {
				return errors.New("follower changed during recording fetch")
			}
			native, prepareErr = prepareNative(ctx, musicTrack{id: t.followerID, cover: t.cover}, f, pos, duration)
		}
		if native != nil {
			defer native.close()
		} else {
			log.Printf("Full Music: native follower recording unavailable; using leader PCM: %v", prepareErr)
		}
	}
	var pcm *groupPCM
	if native == nil {
		pcm, err = prepareGroupPCM(ctx, g.output)
		if err != nil {
			return err
		}
		defer pcm.close()
	}
	if ctx.Err() != nil || !same() || p.interrupts.Load() != gen {
		return errors.New("follower changed during output preparation")
	}
	if err := sendGroup(c, groupMessage{Op: "ready"}); err != nil {
		return err
	}
	if _, err := recvGroup(c, "ping"); err != nil {
		return err
	}
	var rtt time.Duration
	var delta time.Duration
	var lower, upper time.Duration
	synced := kernelClockSynced()
	for i := range clockSamples {
		first := time.Now()
		if err := sendGroup(c, groupMessage{Op: "clock"}); err != nil {
			return err
		}
		sample, err := recvGroup(c, "time")
		if err != nil {
			return err
		}
		elapsed := time.Since(first)
		high := time.Unix(0, sample.Time).Sub(first)
		low := high - elapsed
		synced = synced && sample.ClockSynced
		if i == 0 {
			lower, upper = low, high
		} else {
			lower = max(lower, low)
			upper = min(upper, high)
		}
		if rtt == 0 || elapsed < rtt {
			rtt = elapsed
			delta = time.Unix(0, sample.Time).Sub(first.Add(elapsed / 2))
		}
	}
	if lower <= upper {
		delta = lower + (upper-lower)/2
		// On disciplined clocks a zero offset consistent with every sample
		// is preferable to a correction caused only by asymmetric Wi-Fi.
		if synced && lower <= time.Millisecond && upper >= -time.Millisecond {
			delta = 0
		}
	}
	if rtt > 100*time.Millisecond {
		return errors.New("group clock round trip too slow")
	}
	if err = sendGroup(c, groupMessage{Op: "armed"}); err != nil {
		return err
	}
	m, err := recvGroup(c, "start")
	if err != nil {
		return err
	}
	start := time.Unix(0, m.Time).Add(-delta)
	if wait := time.Until(start); wait < 50*time.Millisecond || wait > 2*time.Second {
		return errors.New("invalid group launch time")
	}
	c.SetDeadline(time.Time{})
	play, cancel := context.WithTimeout(ctx, 21*time.Minute)
	defer cancel()
	userStop := false
	done := make(chan struct{})
	art := musicTrack{state: "active", id: t.followerID, group: t.group, cover: t.cover}
	p.art.replacement.Store(&art)
	defer p.art.replacement.Store(nil)
	go func() {
		defer close(done)
		var activity followerPlayback
		stopEvents := replacementLog{since: start}
		for waitFor(play, 200*time.Millisecond) {
			interrupted := p.interrupts.Load() != gen
			actionStop := (interrupted && p.art.stopAt.Load() >= start.UnixNano()) || stopEvents.poll(groupLog, time.Now()) == "stop"
			activity.playing(groupLog, t.followerID, time.Now())
			if interrupted || actionStop || !same() || (activity.id != "" && activity.updated.After(start)) {
				userStop = actionStop
				cancel()
				c.SetReadDeadline(time.Now())
				return
			}
		}
	}()
	log.Printf("Full Music: group follower track %s, scheduled, clock RTT %d ms", t.followerID, rtt.Milliseconds())
	// Once this group has started, our previous leadership bookmark can
	// never stand in for the position of this new session.
	g.bookmark = groupBookmark{}
	g.previousStale = stale
	g.previousFollower = t
	g.stopped.Store(nil)
	g.resumePolicy.source = t
	g.resumePolicy.sourceRevision = prep.Revision
	var n int64
	if native != nil {
		p.art.renderingNative.Store(true)
		defer p.art.renderingNative.Store(false)
		n, err = native.groupPlay(play, start, prefix, groupReader{c}, func() { c.SetReadDeadline(time.Now()) }, pos, duration)
	} else {
		n, err = pcm.play(play, start, prefix, groupReader{c})
	}
	cancel()
	<-done
	c.SetWriteDeadline(time.Now().Add(time.Second))
	if userStop {
		_ = sendGroup(c, groupMessage{Op: "user-stop"})
		if g.store != nil {
			if idx := g.store.current.Load(); idx != nil {
				if rec, ok := (*idx)[t.followerID]; ok && recordingRevision(rec) == prep.Revision {
					if mark, ok := g.previousPosition(ctx, musicTrack{id: t.followerID}, rec); ok {
						if g.cachedRecording != rec {
							g.forgetRecording()
						}
						g.cachedRecording = rec
						g.bookmark = mark
						g.stopped.Store(&stoppedRecording{mark: mark, revision: prep.Revision})
						log.Printf("Full Music: follower confirmed stop at %d ms", mark.offset.Milliseconds())
					}
				}
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	if n <= groupPrefix {
		return fmt.Errorf("short group audio: %d bytes", n)
	}
	if err = sendGroup(c, groupMessage{Op: "end", Bytes: n}); err != nil {
		return err
	}
	g.previousFollower = musicTrack{}
	g.resumePolicy.source = musicTrack{}
	g.previousStale = musicTrack{}
	log.Printf("Full Music: group follower %s finished (%d bytes)", t.followerID, n)
	return nil
}

type groupReader struct{ c *tls.Conn }

func (r groupReader) Read(b []byte) (int, error) {
	r.c.SetReadDeadline(time.Now().Add(3 * time.Second))
	return r.c.Read(b)
}
