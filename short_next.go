package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// While a replacement plays, Quasar can log a short "next" without issuing
// a player request or publishing a command to Luna. Only match the SDK's own
// spotter event, never arbitrary transcripts or song metadata.
var shortNextLine = regexp.MustCompile(`^\[\d+:\d+\] \[([^\]]+)\] \[sdk\] \[info\] \[command_spotter_capability\.cpp:\d+\] Command phrase spotted: дальше$`)
var nativeRouteLine = regexp.MustCompile(`^\[\d+:\d+\] \[([^\]]+)\] \[sdk\] \[info\] \[directive_sequencer\.cpp:\d+\] routeDirective \([^)]*\)(alice_request\.TEXT_INPUT|listen\.VOICE_INPUT|audio_play(?:\.[^ ]+)?|player_pause(?:\.activation)?|clear_queue(?:\.activation)?|playback_pause|audio_stop|start_multiroom) via ([A-Za-z0-9_]+)(?:[, ]|$)`)

type logCursor struct {
	info   os.FileInfo
	offset int64
}

// Read only newly completed lines; when the file rolls over or shrinks, scan
// a bounded tail. Event timestamps exclude history from previous songs.
func (c *logCursor) read(path string, visit func([]byte)) bool {
	return c.readWhile(path, func(line []byte) bool { visit(line); return true })
}

// A reader may stop before a newly appended line. Save only its offset,
// never a copy of the firmware log or the request payload.
func (c *logCursor) readWhile(path string, visit func([]byte) bool) bool {
	return c.readWindow(path, 64<<10, visit)
}
func (c *logCursor) readWindow(path string, maxRead int64, visit func([]byte) bool) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if c.info == nil || !os.SameFile(c.info, info) || info.Size() < c.offset {
		c.offset = 0
	}
	c.info = info
	if c.offset == info.Size() {
		return true
	}
	start := max(c.offset, info.Size()-maxRead)
	b, err := io.ReadAll(io.NewSectionReader(f, start, info.Size()-start))
	if err != nil {
		return false
	}
	end := bytes.LastIndexByte(b, '\n') + 1
	clipped := start > c.offset
	c.offset = start + int64(end)
	b = b[:end]
	if clipped {
		_, b, _ = bytes.Cut(b, []byte{'\n'})
	}
	for len(b) > 0 {
		var line []byte
		line, b, _ = bytes.Cut(b, []byte{'\n'})
		if !visit(line) {
			c.offset -= int64(len(line) + 1 + len(b))
			break
		}
	}
	return true
}

const shortNextSettle = 5 * time.Second

type replacementLog struct {
	active, rotated               logCursor
	since, hit, suppressNextUntil time.Time
	request, pause, clear         time.Time
	playbackPause, audioStop      time.Time
	routeChange                   time.Time
	stopRequest                   bool
	radio                         *radioControl
	voice                         string
}

func (s *replacementLog) poll(path string, now time.Time) string {
	visit := func(line []byte) {
		var match [][]byte
		switch {
		case bytes.HasSuffix(line, []byte("Command phrase spotted: дальше")):
			match = shortNextLine.FindSubmatch(line)
		case bytes.Contains(line, []byte("] routeDirective ")):
			match = nativeRouteLine.FindSubmatch(line)
		}
		if match == nil {
			return
		}
		ts, err := time.ParseInLocation("2006-01-02 15:04:05.000", string(match[1]), time.UTC)
		if err != nil || !ts.After(s.since) || ts.After(now.Add(200*time.Millisecond)) {
			return
		}
		if len(match) == 2 {
			if ts.After(s.hit) {
				s.hit = ts
			}
			return
		}
		route, handler := string(match[2]), string(match[3])
		switch route {
		case "player_pause", "player_pause.activation":
			if handler == "LegacyPlayerDirectiveHandler" && ts.After(s.pause) {
				s.pause = ts
			}
		case "clear_queue", "clear_queue.activation":
			if handler == "AliceCapability" && ts.After(s.clear) {
				s.clear = ts
			}
		case "start_multiroom":
			if handler == "MultiroomCapability" && ts.After(s.routeChange) {
				s.routeChange = ts
			}
		case "playback_pause":
			if handler == "PlaybackControlCapability" && ts.After(s.playbackPause) {
				s.playbackPause = ts
			}
		case "audio_stop":
			if handler == "AudioPlayerCapability" && ts.After(s.audioStop) {
				s.audioStop = ts
			}
		default:
			if ts.After(s.request) {
				s.request = ts
				s.voice = ""
				if s.radio != nil && route == "listen.VOICE_INPUT" && handler == "AliceCapability" {
					if id := inputRequestID.FindSubmatch(line); id != nil {
						s.voice = sessionFingerprint(strings.ToLower(string(id[1])))
					}
				}
				s.stopRequest = route == "listen.VOICE_INPUT" || (route == "alice_request.TEXT_INPUT" && handler == "AliceCapability")
			}
		}
	}
	s.rotated.read(path+".1", visit)
	if !s.active.read(path, visit) {
		return ""
	}
	// The native queue was already paused by our handoff. A fresh voice request
	// followed by the firmware's pause + clear pair is a new stop, even if the
	// final transcript never reaches the plugin. Text requests are eligible
	// only after the handoff has completed. Never use the triggering pause,
	// a lone pause, or an earlier replacement's log records as a stop signal.
	// Native music rendered by mediad can use playback_pause + audio_stop
	// instead. Never pair a directive from one handler path with the other.
	paired := func(pause, stop time.Time) bool {
		return !pause.Before(s.request) && !stop.Before(s.request) &&
			pause.Sub(stop).Abs() <= 250*time.Millisecond && pause.Sub(s.request) <= 10*time.Second &&
			now.Sub(stop) >= 0 && now.Sub(stop) < 4*time.Second
	}
	if s.stopRequest && (paired(s.pause, s.clear) || paired(s.playbackPause, s.audioStop)) {
		return "stop"
	}
	if s.radio != nil {
		// A cancelled, ordinary voice request needs a matching SDK listen
		// in this playback session. A later selection invalidates it.
		if v := s.radio.claimed.Load(); v != nil && v.request == s.voice && v.at.After(s.hit) {
			s.hit = v.at
		}
		if s.routeChange.After(s.hit) || s.pause.After(s.hit) || s.clear.After(s.hit) || s.playbackPause.After(s.hit) || s.audioStop.After(s.hit) {
			return ""
		}
	}
	age := now.Sub(s.hit)
	if s.hit.After(s.request) && s.hit.After(s.suppressNextUntil) && age >= 600*time.Millisecond && age < 4*time.Second {
		return "next"
	}
	return ""
}

func (p fullPlayer) watchTransport(watch, service context.Context, since time.Time, quiet func() bool, path string, queue replacementQueue) time.Time {
	events := replacementLog{since: since}
	var next string
	switch queue {
	case musicQueue:
		next = "дальше"
	case radioQueue:
		events.radio = p.art.radioControl.Load()
		track := p.art.replacement.Load()
		if events.radio == nil || track == nil {
			return time.Time{}
		}
		next = radioNextCommand(track.id)
	}
	var lastSubmission time.Time
	var input playerInputLog
	for waitFor(watch, 200*time.Millisecond) {
		action := events.poll(path, time.Now())
		if track := p.art.replacement.Load(); track != nil && track.group == "" && p.art.rooms != nil && p.art.rooms.stopped.Load() != nil {
			request := input.latest(path, p.art, time.Now())
			if request.everywhere && request.play && request.at.After(since) {
				p.interrupts.Add(1)
				return lastSubmission
			}
		}
		if current := p.art.replacement.Load(); current != nil && current.group == "" && p.art.renderingNative.Load() && p.art.rooms != nil && !events.routeChange.IsZero() && time.Since(events.routeChange) < 2*time.Second && quiet() && p.art.rooms.confirmedRoute(path, events.routeChange, time.Now()) != "" {
			p.art.promotionCover.Store(current)
			p.art.promoteAt.Store(events.routeChange.UnixNano())
			p.interrupts.Add(1)
			return lastSubmission
		}
		if action == "" || !quiet() {
			continue
		}
		if action == "stop" {
			p.art.stopAt.Store(time.Now().UnixNano())
			p.interrupts.Add(1)
			log.Print("Full Music: replacement control: native player pause and queue clear")
			return lastSubmission
		}
		if next == "" {
			continue
		}
		hit := events.hit
		submitted := false
		// The interactive client takes time to start. Recheck the native
		// request log and selection immediately before it writes the command.
		// Once submitted, let q finish normally even if the new track starts.
		allowed := func() bool {
			submitted = watch.Err() == nil && events.poll(path, time.Now()) == "next" && quiet()
			if submitted && events.radio != nil {
				submitted = events.hit.Equal(hit) && events.radio.active()
			}
			return submitted
		}
		err := p.command(service, next, allowed)
		if submitted {
			if err != nil {
				log.Printf("Full Music: next submission: %v", err)
			} else if events.radio != nil {
				log.Print("Full Music: requested music instead of advancing radio")
			} else {
				log.Print("Full Music: forwarded short next")
			}
			// Allow another explicit attempt if the queue never moves. Old or
			// repeated detections must not issue another advance in the meantime.
			lastSubmission = time.Now()
			events.suppressNextUntil = lastSubmission.Add(shortNextSettle)
			continue
		}
		if hit.After(events.suppressNextUntil) {
			events.suppressNextUntil = hit
		}
	}
	return lastSubmission
}
