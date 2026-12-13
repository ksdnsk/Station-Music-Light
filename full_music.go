package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

type fullPlayer struct {
	state      func() musicTrack
	command    func(context.Context, string, func() bool) error
	art        *nativeArtwork
	interrupts *atomic.Uint64
}

func runFullMusic(ctx context.Context, art *nativeArtwork, interrupts *atomic.Uint64, clockedPCM bool) {
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var store indexStore
	art.library.Store(&store)
	defer art.library.Store(nil)
	var recovery recoveryGate
	var editions editionGate
	done := make(chan struct{})
	go func() { defer close(done); store.refresh(ctx, client) }()
	defer func() { <-done }()
	p := fullPlayer{replacementTrack, quasarText, art, interrupts}
	var group *musicGroup
	if clockedPCM {
		group = loadGroup()
	}
	if group != nil {
		art.rooms = group
		group.store = &store
		group.client = client
		defer group.forgetRecording()
		listenerDone := make(chan struct{})
		go func() { defer close(listenerDone); group.listen(ctx, p) }()
		defer func() { <-listenerDone }()
		volumeDone := make(chan struct{})
		go func() { defer close(volumeDone); group.watchVolume(ctx, p, groupLog) }()
		defer func() { <-volumeDone }()
	} else {
		group = &musicGroup{}
		defer group.forgetRecording()
	}
	selected := p.state()
	last, lastGroup := selected.id, selected.group
	var follower followerPlayback
	var nextJoin time.Time
	poll := time.NewTicker(120 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		}
		t := p.state()
		if group != nil {
			// Never bypass an outstanding decision if an incoming offer
			// briefly owns the group between the two selection checks.
			if !group.use.TryLock() {
				continue
			}
			editionHandled, editionErr := editions.try(ctx, p, client, &store, group, t, groupLog)
			if editions.consumed.After(recovery.consumed) {
				recovery.consumed = editions.consumed
			}
			if editionHandled {
				group.use.Unlock()
				if editionErr != nil && ctx.Err() == nil {
					log.Printf("Full Music: full edition: %v", editionErr)
				}
				continue
			}
			if request := recovery.ready(p.art, t, time.Now(), groupQuiet); request != nil {
				err := p.recoverSong(ctx, client, &store, group, request, groupQuiet)
				group.use.Unlock()
				if err != nil && ctx.Err() == nil {
					log.Printf("Full Music: unavailable track %s: %v", request.song.id, err)
				}
				continue
			}
			handled, err := group.handleResume(ctx, p, t, groupLog, time.Now())
			if group.resumePolicy.pending != nil {
				// The native selection arrived before its classifier. Do not start
				// a solo replacement or mark this track as already processed.
				group.use.Unlock()
				continue
			}
			if handled {
				group.use.Unlock()
				last, lastGroup = t.id, t.group
				if err != nil && ctx.Err() == nil {
					last = ""
					log.Printf("Full Music: group resume: %v", err)
				}
				continue
			}
			// A reservation can render a real new group while Quasar still
			// exposes the preceding, already-paused follower snapshot.
			if group.previousStale.followerID != "" && t == group.previousStale {
				group.use.Unlock()
				continue
			}
			group.previousStale = musicTrack{}
			if resumed, err := group.resumeEdition(ctx, p, client, &store, t, groupLog); resumed {
				group.use.Unlock()
				if err != nil && ctx.Err() == nil {
					log.Printf("Full Music: resume edition: %v", err)
				}
				continue
			}
			group.expireRecording(t, time.Now())
			prev := group.previousFollower
			if (t.id != "" && t.id != prev.followerID) || (t.followerID != "" && (t.followerID != prev.followerID || t.group != prev.group || t.leader != prev.leader)) {
				group.previousFollower = musicTrack{}
			}
			group.use.Unlock()
		}
		if t.state == "unknown" {
			continue
		}
		if group != nil && t.followerID != "" && t.group != "" && group.peer(t.leader) && !time.Now().Before(nextJoin) {
			// Only the leader selects/decodes the replacement. A follower can join
			// before its catalogue has loaded or before the first log heartbeat.
			live := follower.playing(groupLog, t.followerID, time.Now())
			if !live {
				if info, err := os.Stat("/tmp/directiveSequencerState.proto"); err == nil {
					age := time.Since(info.ModTime())
					live = age >= 0 && age < 35*time.Second
				}
			}
			if live {
				group.follow(ctx, p, t)
			}
			nextJoin = time.Now().Add(time.Second)
		}
		if t.id == "" {
			last = ""
			continue
		}
		if t.id == last && t.group == lastGroup {
			continue
		}
		index := store.current.Load()
		if index == nil {
			continue
		}
		if _, ok := (*index)[t.id]; !ok {
			continue
		}
		if group != nil && !group.use.TryLock() {
			continue
		}
		last, lastGroup = t.id, t.group
		err := p.replace(ctx, client, &store, t, group)
		if group != nil {
			group.use.Unlock()
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("Full Music: track %s: %v", t.id, err)
		}
	}
}
func (p fullPlayer) replace(ctx context.Context, c *http.Client, store *indexStore, t musicTrack, group *musicGroup) error {
	return p.replaceSelection(ctx, c, store, t, group, nil, nil)
}
func (p fullPlayer) replaceSelection(ctx context.Context, c *http.Client, store *indexStore, selected musicTrack, group *musicGroup, returning *groupReturn, recovered *recoveryPlan) error {
	t := selected
	if returning != nil {
		t = returning.track
	}
	if returning == nil && t.group != "" && (group == nil || len(group.Members) < 2) {
		// Group audio needs peers. Artwork remains independent of this worker.
		return nil
	}
	matches := func(current musicTrack) bool {
		if recovered != nil {
			if recovered.source.state != "" {
				return sameEditionSource(current, recovered.source) && recovered.current()
			}
			return current.quiet() && recovered.current()
		}
		if returning != nil && selected.quiet() {
			return current.quiet()
		}
		return current.state != "airplay" && current.id == selected.id && current.group == selected.group
	}
	// Preparation never interrupts the original. If the owner skipped or paused
	// during a download or decode, leave the new playback alone.
	observed := time.Now()
	generation := p.interrupts.Load()
	index := store.current.Load()
	var err error
	// Promotion reuses the already validated, still-open recording of this
	// very selection. A catalog change or an expired bookmark requires a fetch.
	if recovered == nil && (group == nil || group.cached == nil || group.bookmark.id != t.id || time.Since(group.bookmark.at) > 2*time.Minute || index == nil || (*index)[t.id] != group.cachedRecording) {
		index, err = store.update(ctx, c)
		if err != nil {
			return nil
		}
	}
	if index == nil {
		return nil
	}
	rec, ok := (*index)[t.id]
	if returning != nil && !ok {
		rec = resumeRecording(ctx, c, *index, t.id)
		ok = rec.url != ""
	}
	if recovered != nil {
		rec, ok = recovered.recording, index == recovered.index
	}
	if !ok || !matches(p.state()) || (returning != nil && recordingRevision(rec) != returning.saved.revision) {
		return nil
	}
	if recovered == nil && group != nil && group.bookmark.id == t.id && (group.cachedRecording != rec || (t.group == "" && group.bookmark.session == "" && !group.bookmark.solo)) {
		group.bookmark = groupBookmark{}
		group.forgetRecording()
	}
	if recovered == nil && returning == nil && group != nil && group.previousFollower.followerID == t.id {
		if b, ok := group.previousPosition(ctx, t, rec); ok {
			if group.cachedRecording != rec {
				group.forgetRecording()
			}
			group.bookmark = b
			group.cachedRecording = rec
			log.Printf("Full Music: previous leader stopped track %s at %d ms", t.id, b.offset.Milliseconds())
		}
		group.previousFollower = musicTrack{}
	}
	lifetime, cancel := context.WithCancel(ctx)
	defer cancel()
	watch, stopWatch := context.WithCancel(lifetime)
	watchDone := make(chan struct{})
	// The edition guard owns a log cursor. Join the selection watcher on all
	// exits (including a failed fetch) before the next request can reuse it.
	defer func() { stopWatch(); <-watchDone }()
	go func() {
		defer close(watchDone)
		for waitFor(watch, 250*time.Millisecond) {
			current := p.state()
			if p.interrupts.Load() != generation || (current.state != "unknown" && !matches(current)) {
				cancel()
				return
			}
		}
	}()
	var f *os.File
	var duration time.Duration
	if group != nil && group.cached != nil && group.cachedRecording == rec && group.bookmark.id == t.id {
		duration = group.cachedDuration
		f = group.cached
		group.cached = nil
	}
	if f == nil {
		f, err = downloadRecording(lifetime, c, rec)
	}
	if err != nil {
		if lifetime.Err() != nil {
			return nil
		}
		return fmt.Errorf("audio unavailable")
	}
	// An open file and a parsed duration are not proof that the decoder
	// and the catalog accepted this recording. Keep the bookmark on failure.
	validated := false
	defer func() {
		if validated && group != nil && group.bookmark.id == t.id && ctx.Err() == nil {
			group.forgetRecording()
			group.cached = f
			group.cachedRecording = rec
			group.cachedDuration = duration
			return
		}
		f.Close()
	}()
	limit := time.AfterFunc(3*time.Minute, cancel)
	defer limit.Stop()
	var d *pcmDecoder
	// The same open file already passed the length and decoder checks. Reserve
	// the group and pause the wrong stock stream before restarting its decoder.
	if duration == 0 || t.group == "" {
		duration, err = recordingDuration(f)
		slow := errors.Is(err, errUnsupported)
		if err != nil && !slow {
			return err
		}
		d, err = openRecording(lifetime, f)
		if err != nil {
			// Superseding a selection can kill the decoder before its first
			// PCM block. The resulting pipe EOF is not a corrupt recording.
			if lifetime.Err() != nil {
				return nil
			}
			return fmt.Errorf("cannot decode replacement: %w", err)
		}
		defer d.close()
		if slow {
			duration, err = d.duration()
			if err != nil {
				return err
			}
			d, err = openRecording(lifetime, f)
			if err != nil {
				return err
			}
			defer d.close()
		}
		if duration < time.Second || duration > 20*time.Minute {
			return fmt.Errorf("unsupported recording length")
		}
		if rec.durationMS > 0 {
			delta := duration - time.Duration(rec.durationMS)*time.Millisecond
			if delta < -5*time.Second || delta > 5*time.Second {
				return fmt.Errorf("catalog duration mismatch")
			}
		}
	}
	validated = true
	stopWatch()
	<-watchDone
	limit.Stop()
	if lifetime.Err() != nil {
		return nil
	}
	if latest := p.state(); latest.id == t.id && latest.cover != "" {
		t.cover = latest.cover
	}
	valid := func() bool {
		latest := store.current.Load()
		if recovered != nil {
			return (recovered.deadline.IsZero() || time.Now().Before(recovered.deadline)) && latest == recovered.index && p.interrupts.Load() == generation && recovered.current()
		}
		if returning != nil && originalTrackURL.MatchString(rec.url) {
			return latest == index && p.interrupts.Load() == generation
		}
		return latest != nil && (*latest)[t.id] == rec && p.interrupts.Load() == generation
	}
	if !valid() || !matches(p.state()) {
		return nil
	}
	if returning != nil {
		if group.cached != nil && group.cachedRecording != rec {
			group.forgetRecording()
		}
		group.cachedRecording = rec
		allowed := func() bool { return valid() && matches(p.state()) && returning.current() }
		if !allowed() {
			return nil
		}
		return group.leadPaused(ctx, p, t, d, f, observed, duration, allowed, selected.quiet(), nil, returning)
	}
	requested := time.Now()
	beforePause := func() bool { requested = time.Now(); return valid() && p.state().group == t.group }
	if recovered != nil && recovered.source.group != "" {
		// The authenticated offer keeps the actual native queue ID separate
		// from the original sent to all rooms. A new request starts at zero.
		redirect := &groupReturn{track: t, selected: recovered.source, current: recovered.current}
		allowed := func() bool { return valid() && sameEditionSource(p.state(), recovered.source) }
		group.forgetRecording()
		group.cachedRecording = rec
		return group.leadPaused(ctx, p, t, d, f, observed, duration, allowed, false, nil, redirect)
	}
	if t.group != "" {
		group.cachedRecording = rec
		return group.lead(ctx, p, t, d, f, observed, duration, beforePause)
	}
	var continuing *soloPlayback
	defer func() {
		if continuing != nil {
			continuing.stop()
		}
		p.art.promotionCover.Store(nil)
	}()
	playSoloTrack := func(session context.Context) error {
		if recovered != nil && recovered.source.state != "" {
			if !recovered.current() {
				return errMusicSuperseded
			}
			recovered.startedPlayback = true
			group.resumePolicy.localChoice = time.Now()
			group.forgetRecording()
			group.cachedRecording = rec
			group.bookmark = groupBookmark{}
		}
		offset, source := time.Duration(0), "new voice selection"
		if recovered == nil {
			offset, source = handoffPosition(t.id, observed, requested)
		}
		if recovered != nil && recovered.resume.solo {
			offset, source = recovered.resume.offset, "stopped replacement"
		} else if group != nil && recovered == nil {
			resumeAt := group.bookmark.resumeIntent(t, p.art, observed)
			offset, source = group.bookmark.handoff(t, resumeAt, time.Now(), offset, source)
			group.bookmark = groupBookmark{}
		}
		if offset >= duration {
			return fmt.Errorf("native position exceeds recording duration")
		}
		log.Printf("Full Music: track %s: handoff after %d ms, offset %d ms (%s), cover=%t", t.id, time.Since(observed).Milliseconds(), offset.Milliseconds(), source, t.cover != "")
		limited, end := context.WithTimeout(session, duration-offset+20*time.Second)
		defer end()
		stopDecode := context.AfterFunc(limited, cancel)
		defer stopDecode()
		var n int64
		var err error
		played := time.Duration(0)
		var playing *soloPlayback
		if p.art.nativeMusic.Load() && nativeMP3(f) {
			// Prepare under the solo cancellation scope. Once started, only a
			// positively identified promotion may extend playback beyond it.
			nativeCtx, stopNative := context.WithTimeout(ctx, duration-offset+20*time.Second)
			stopPrepare := context.AfterFunc(limited, stopNative)
			media, e := prepareNative(nativeCtx, t, f, offset, duration)
			stopPrepare()
			if media != nil {
				playing = playSolo(nativeCtx, stopNative, media)
			} else {
				stopNative()
				if limited.Err() == nil {
					log.Printf("Full Music: native music unavailable, retaining PCM: %v", e)
				}
			}
		}
		if playing != nil {
			p.art.renderingNative.Store(true)
			defer p.art.renderingNative.Store(false)
			select {
			case <-playing.done:
			case <-limited.Done():
			}
			if origin := playing.active(); origin != nil && ctx.Err() == nil && p.art.promotionCover.Load() != nil && p.art.promoteAt.Load() > requested.UnixNano() && p.art.stopAt.Load() < p.art.promoteAt.Load() {
				continuing = playing
				played = origin.position(time.Now()) - offset
				err = limited.Err()
			} else {
				playing.stop()
				media := playing.song
				err = playing.err
				played = media.last - offset
				if err == nil {
					played = duration - offset
				}
				if !media.final && !media.start.IsZero() {
					played = max(played, min(time.Since(media.start), played+1500*time.Millisecond))
				}
			}
			n = int64(played/time.Millisecond) * bytesPerSecond / 1000
		} else {
			n, err = d.play(limited, offset, duration)
			if !d.outputStart.IsZero() {
				played = min(time.Since(d.outputStart), pcmDuration(n))
			}
		}
		if group != nil && (recovered == nil || recovered.source.state != "radio") && played > 0 && (limited.Err() != nil || errors.Is(err, errMusicSuperseded)) {
			next := p.state()
			now := time.Now()
			promotion := time.Unix(0, p.art.promoteAt.Load())
			if (next.id == t.id && next.group != "") || (promotion.After(requested) && now.Sub(promotion) < 5*time.Second) {
				group.bookmark = groupBookmark{id: t.id, at: now, offset: offset + played, promotion: true}
			} else if next.quiet() && ctx.Err() == nil && offset+played+time.Second < duration {
				stopped := time.Unix(0, p.art.stopAt.Load())
				if stopped.Before(requested) && errors.Is(err, errMusicSuperseded) {
					events := replacementLog{since: requested}
					if events.poll(groupLog, now) == "stop" {
						stopped = now
					}
				}
				if !stopped.Before(requested) {
					group.bookmark = groupBookmark{id: t.id, at: stopped, offset: offset + played, native: offset, solo: true}
					if recovered != nil {
						group.bookmark.queueID, group.bookmark.cover = recovered.source.id, t.cover
					}
					log.Printf("Full Music: solo stop at %d ms", group.bookmark.offset.Milliseconds())
				}
			}
		}
		if err == nil {
			log.Printf("Full Music: track %s: replacement finished (%d output bytes)", t.id, n)
		}
		return err
	}
	if recovered != nil && recovered.source.state == "" {
		// No paused native selection belongs to this request. Never pause,
		// advance or resume the owner's dormant queue, even on output error.
		if !valid() || !p.state().quiet() || !recovered.idle() {
			return nil
		}
		recovered.started()
		return p.renderPaused(ctx, t, generation, noQueue, playSoloTrack)
	}
	var soloResult error
	if recovered != nil {
		allowed := func() bool { return valid() && sameEditionSource(p.state(), recovered.source) }
		soloResult = p.takeOverSelection(ctx, recovered.source, t, allowed, playSoloTrack)
	} else {
		soloResult = p.takeOver(ctx, t, beforePause, playSoloTrack)
	}
	if group == nil || !group.bookmark.promotion || !p.state().quiet() || ctx.Err() != nil {
		return soloResult
	}
	routeAt := time.Unix(0, p.art.promoteAt.Load())
	if routeAt.Before(requested) {
		return soloResult
	}
	route := group.confirmedRoute(groupLog, routeAt, time.Now())
	if route == "" {
		return soloResult
	}
	t.group = route
	rev := p.interrupts.Load()
	stillSelected := func() bool {
		idx := store.current.Load()
		return ctx.Err() == nil && idx != nil && ((*idx)[t.id] == rec || recovered != nil && idx == recovered.index) && p.interrupts.Load() == rev && p.state().quiet() && p.art.stopAt.Load() < routeAt.UnixNano()
	}
	if !stillSelected() {
		return soloResult
	}
	group.cachedRecording = rec
	log.Printf("Full Music: using confirmed native route for %d stations", len(group.Members))
	err = group.leadPaused(ctx, p, t, nil, f, observed, duration, stillSelected, true, continuing, nil)
	if errors.Is(err, errGroupUnavailable) && stillSelected() {
		if continuing != nil {
			continuing.stop()
		}
		return p.command(ctx, "продолжи", stillSelected)
	}
	return err
}

func (p fullPlayer) takeOver(ctx context.Context, t musicTrack, valid func() bool, play func(context.Context) error) error {
	return p.takeOverSelection(ctx, t, t, valid, play)
}
func (p fullPlayer) takeOverSelection(ctx context.Context, native, t musicTrack, valid func() bool, play func(context.Context) error) error {
	generation := p.interrupts.Load()
	sameQueue := func(s musicTrack) bool {
		if native.state == "radio" {
			return sameEditionSource(s, native)
		}
		return s.id == native.id
	}
	selected := func() bool { return valid() && sameQueue(p.state()) }
	if err := p.command(ctx, "пауза", selected); err != nil {
		if errors.Is(err, errMusicSuperseded) {
			return nil
		}
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	stable := 0
	for stable < 2 {
		if p.interrupts.Load() != generation {
			return nil
		}
		s := p.state()
		switch {
		case s.quiet():
			stable++
		case s.state == "unknown" || sameQueue(s):
			stable = 0
		default:
			return nil
		}
		if stable >= 2 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("native pause not confirmed")
		}
		if !waitFor(ctx, 200*time.Millisecond) {
			return ctx.Err()
		}
	}
	if native.state == "radio" {
		// A mistaken station has no song queue to advance or restart.
		return p.renderPaused(ctx, t, generation, radioQueue, play)
	}
	return p.playPaused(ctx, t, generation, play)
}
func (p fullPlayer) playPaused(ctx context.Context, t musicTrack, generation uint64, play func(context.Context) error) error {
	return p.renderPaused(ctx, t, generation, musicQueue, play)
}

type replacementQueue uint8

const (
	noQueue replacementQueue = iota
	musicQueue
	radioQueue
)

func (p fullPlayer) renderPaused(ctx context.Context, t musicTrack, generation uint64, queue replacementQueue, play func(context.Context) error) error {
	quiet := func() bool { return ctx.Err() == nil && p.interrupts.Load() == generation && p.state().quiet() }
	if !quiet() {
		return nil
	}
	session, cancel := context.WithCancel(ctx)
	result := make(chan error, 1)
	p.art.replacement.Store(&t)
	if queue == radioQueue {
		control := &radioControl{active: func() bool { return p.art.replacement.Load() == &t && quiet() }}
		p.art.radioControl.Store(control)
		defer p.art.radioControl.Store(nil)
	}
	go func() { result <- play(session) }()
	watch, stopWatch := context.WithCancel(session)
	watchDone := make(chan struct{})
	var lastShortNext time.Time
	started := time.Now()
	go func() {
		defer close(watchDone)
		lastShortNext = p.watchTransport(watch, ctx, started, quiet, groupLog, queue)
	}()
	defer func() {
		stopWatch()
		<-watchDone
	}()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	defer cancel()
	defer p.art.replacement.Store(nil)
	for {
		select {
		case <-ctx.Done():
			cancel()
			<-result
			return ctx.Err()
		case <-tick.C:
			if !quiet() {
				cancel()
				<-result
				return nil
			}
		case err := <-result:
			p.art.replacement.Store(nil)
			stopWatch()
			<-watchDone
			if queue != musicQueue {
				return err
			}
			if !quiet() || errors.Is(err, errMusicSuperseded) || time.Since(lastShortNext) < shortNextSettle {
				return nil
			}
			if err != nil {
				if resumeErr := p.command(ctx, "продолжи", quiet); resumeErr != nil {
					return fmt.Errorf("output failed; native resume: %w", resumeErr)
				}
				return fmt.Errorf("output failed (%w); requested native resume", err)
			}
			return p.command(ctx, "дальше", quiet)
		}
	}
}
