package main

import (
	"context"
	"strconv"
	"time"
)

const groupResumeWindow = 5 * time.Minute

type resumeRequest struct {
	edition          *editionRequest
	song             songRef
	at               time.Time
	play, everywhere bool
	scopedTrack      string // only for a typed redirect without a final phrase or a classifier decision
	unresolved       bool   // input was logged, but classification has not arrived yet
	spotter          bool   // local commands need not open an Alice request
}

func (l *playerInputLog) latest(path string, art *nativeArtwork, now time.Time) resumeRequest {
	// A native group route describes what the firmware decided to play. A text
	// redirect needs separate proof of prior pause; a final phrase wins.
	available := l.read(path, now)
	req := resumeRequest{at: l.request, play: available && l.has(continueFrame)}
	if available && len(l.intents) == 0 {
		req.scopedTrack = l.scopedTrack
		req.unresolved = !l.request.IsZero() && l.frame.IsZero() && l.scopedTrack == ""
	}
	// A final voice volume command has its own SDK request but no new
	// selection. Only skip that one request, never a later title or text input.
	if vol := time.Unix(0, art.volumeAt.Load()); available && l.voice && !vol.Before(l.request) && vol.Sub(l.request) < 8*time.Second {
		req = l.previous
	}
	if speech := art.lastSpeech.Load(); speech != nil && !speech.at.Before(req.at) {
		request := req.at
		req = *speech
		// Recognizer final and classifier frame can describe one utterance.
		if !speech.spotter && !request.IsZero() && speech.at.Sub(request) < 8*time.Second {
			req.at = request
		}
	}
	return req
}

type groupReturn struct {
	saved           stoppedRecording
	track, selected musicTrack
	local           bool // firmware kept a group on a plain, local resume
	current         func() bool
}

// The SDK can publish the selected song before classifying its request.
// Keep stock playback running; never block the poll loop or the group mutex.
type pendingSelection struct {
	request, since time.Time
}

const selectionGrace = 480 * time.Millisecond

type groupResumePolicy struct {
	pending              *pendingSelection
	input                playerInputLog
	pause                pausedRequest
	previous             musicTrack
	source               musicTrack // last actual follower stream, for rooms which didn't issue stop
	sourceRevision       string     // pinned by the authenticated prepare message
	localChoice, handled time.Time
}

// Remember whether the output was idle *before the request*. The stock
// player is normally already running again when its group selection arrives.
// A gap (e.g. while Full Music owned a solo output) is not evidence of pause.
type pausedRequest struct{ since, lastSample, input, fromPause time.Time }

func (p *pausedRequest) observe(at, now time.Time, idle bool) {
	continuous := !p.lastSample.IsZero() && now.Sub(p.lastSample) >= 0 && now.Sub(p.lastSample) <= time.Second
	if !at.Equal(p.input) {
		p.input = at
		p.fromPause = time.Time{}
		if continuous && !p.since.IsZero() && !at.Before(p.since) && !at.After(now) {
			p.fromPause = at
		}
	}
	if !idle {
		p.since = time.Time{}
	} else if p.since.IsZero() || !continuous {
		p.since = now
	}
	p.lastSample = now
}
func (p *pausedRequest) resolve(req resumeRequest, t musicTrack) resumeRequest {
	if req.scopedTrack != "" && p.fromPause.Equal(req.at) && t.state == "active" && t.group != "" && t.id == req.scopedTrack {
		req.play = true
		req.everywhere = true
	}
	return req
}

func (r *groupResumePolicy) applies(mark groupBookmark, req resumeRequest) bool {
	if !req.play || mark.session == "" || !req.at.After(mark.at) {
		return false
	}
	return req.everywhere || (!r.localChoice.After(mark.at) && req.at.Sub(mark.at) <= groupResumeWindow)
}

// Decide before expiring the local bookmark or looking up the selected ID:
// the automatic native selection can be an unrelated, uncatalogued song.
func (r *groupResumePolicy) choose(ctx context.Context, g *musicGroup, t musicTrack, req resumeRequest, now time.Time, newSelection bool) *groupReturn {
	age := now.Sub(req.at)
	if !req.play || age < 0 || age > 12*time.Second || !req.at.After(r.handled) {
		if newSelection && t.id != "" {
			r.localChoice = now
		}
		return nil
	}
	if t.state == "airplay" || t.followerID != "" {
		return nil
	}
	if t.id == "" && (!t.quiet() || age < 3*time.Second) {
		return nil
	}
	saved := g.stopped.Load()
	if saved == nil && r.source.followerID != "" && g.store != nil {
		rev := r.sourceRevision
		if rev == "" {
			if index := g.store.current.Load(); index != nil {
				if rec, ok := (*index)[r.source.followerID]; ok {
					rev = recordingRevision(rec)
				}
			}
		}
		if rev != "" {
			if mark, ok := g.fetchPosition(ctx, r.source, r.source.followerID, rev); ok {
				saved = &stoppedRecording{mark, rev}
				g.stopped.Store(saved)
			}
		}
	}
	if saved == nil {
		r.handled = req.at
		return nil
	}
	if !r.applies(saved.mark, req) {
		if !req.everywhere && t.id != "" && t.group != "" && req.at.After(saved.mark.at) {
			r.handled = req.at
			return &groupReturn{selected: t, local: true}
		}
		if newSelection {
			r.localChoice = now
		}
		return nil
	}
	r.handled = req.at
	route := t.group
	if route == "" {
		route = sessionFingerprint(saved.mark.session + ":" + g.Self + ":" + strconv.FormatInt(req.at.UnixNano(), 10))
	}
	track := musicTrack{state: "active", group: route, id: saved.mark.id}
	if t.id == track.id {
		track.cover = t.cover
	} else if r.source.followerID == track.id {
		track.cover = r.source.cover
	} else {
		track.cover = saved.mark.cover
	}
	return &groupReturn{saved: *saved, selected: t, track: track}
}

// Called with g.use held. Keep the saved group independent of local solo
// bookmarks, including when a new title is outside the replacement catalog.
func (g *musicGroup) handleResume(ctx context.Context, p fullPlayer, t musicTrack, path string, now time.Time) (bool, error) {
	r := &g.resumePolicy
	pending := r.pending
	r.pending = nil
	if g.stopped.Load() == nil && r.source.followerID == "" {
		return false, nil
	}
	if t.state == "airplay" && r.previous.state != "airplay" {
		r.localChoice = now
	}
	req := r.input.latest(path, p.art, now)
	idle := (t.quiet() || (t.followerID != "" && (t == r.source || t == g.previousStale))) && p.art.replacement.Load() == nil && groupQuiet()
	r.pause.observe(r.input.request, now, idle)
	req = r.pause.resolve(req, t)
	fresh := t.id != "" && (t.id != r.previous.id || t.group != r.previous.group)
	if pending != nil {
		if fresh || t.id == "" || !req.at.Equal(pending.request) {
			// Do not let a late frame claim a different selection, even if
			// it was explicitly addressed to every room.
			r.handled = pending.request
			r.localChoice = pending.since
			pending = nil
		} else {
			fresh = true
		}
	}
	r.previous = t
	if req.at.After(r.handled) && (p.art.stopAt.Load() >= req.at.UnixNano() || t.state == "airplay") {
		r.handled = req.at
	}
	if fresh && req.unresolved && req.at.After(r.handled) && now.Sub(req.at) <= 5*time.Second {
		if pending == nil {
			pending = &pendingSelection{request: req.at, since: now}
		}
		if now.Sub(pending.since) < selectionGrace {
			r.pending = pending
			return false, nil
		}
		r.handled = req.at
	}
	// Some firmware leaves the former follower snapshot in place after stop.
	// Treat it as idle only for our own last session and a verified idle output.
	if req.play && req.at.After(r.handled) && t.followerID != "" && (t == g.previousStale || t == r.source) && groupQuiet() {
		var activity followerPlayback
		if !activity.playing(path, t.followerID, now) {
			stale, read := t, p.state
			p.state = func() musicTrack {
				cur := read()
				if cur == stale {
					return musicTrack{state: "empty"}
				}
				return cur
			}
			t = p.state()
		}
	}
	plan := r.choose(ctx, g, t, req, now, fresh)
	if plan == nil {
		if fresh {
			g.previousFollower = musicTrack{}
			if g.bookmark.session != "" {
				g.bookmark = groupBookmark{}
				g.forgetRecording()
			}
		}
		return false, nil
	}
	plan.current = func() bool {
		latest := r.pause.resolve(r.input.latest(path, p.art, time.Now()), t)
		return latest.play && latest.at.Equal(req.at) && latest.everywhere == req.everywhere && p.art.stopAt.Load() < req.at.UnixNano()
	}
	if plan.local {
		allowed := func() bool {
			cur := p.state()
			return cur.id == t.id && cur.group == t.group && plan.current()
		}
		return true, p.command(ctx, "играй только здесь", allowed)
	}
	// playPaused can restore stock playback after an output failure with its
	// own "continue". Do not feed that request back into this same bookmark.
	send := p.command
	p.command = func(ctx context.Context, word string, allowed func() bool) error {
		err := send(ctx, word, allowed)
		if word == "продолжи" && err == nil {
			r.handled = time.Now()
		}
		return err
	}
	err := p.replaceSelection(ctx, g.client, g.store, t, g, plan, nil)
	// The stock answer may arrive during a download started on an empty queue.
	// Rebind once to that active selection if this very request is still current.
	if current := g.stopped.Load(); t.quiet() && current != nil && current.mark == plan.saved.mark && p.state().id != "" && plan.current() {
		r.handled = time.Time{}
	}
	return true, err
}
