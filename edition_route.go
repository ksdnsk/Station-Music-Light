package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Mini 2: listen.VOICE_INPUT and audio_play.activation shared one vins ID
// for each of the two title requests. A pre-existing player or a later
// selection of the same ID is not a response to that request.
type editionGate struct {
	previous, active                     logCursor
	last, heard, play, consumed, claimed time.Time
	voice, answer                        string
	radio                                string
	pending                              string // newer input pending classification; never pause while unresolved
	until                                time.Time
	pendingVoice                         bool
	lastInput                            time.Time
}

var radioStats = regexp.MustCompile(`^\[\d+:\d+\] \[([^\]]+)\] \[media\] \[info\] \[media_stats\.cpp:\d+\] event=track_(start|finished), payload=(.+)$`)

func (g *editionGate) radioEvent(line []byte, now time.Time) {
	m := radioStats.FindSubmatch(line)
	if m == nil {
		return
	}
	at, err := time.ParseInLocation("2006-01-02 15:04:05.000", string(m[1]), time.UTC)
	if err != nil || at.Before(g.last) || at.Before(g.play) || at.After(now.Add(200*time.Millisecond)) {
		return
	}
	g.radio = ""
	if string(m[2]) != "start" || g.answer == "" || at.Sub(g.play) > time.Second {
		return
	}
	var row struct{ AnalyticsContextName, ID, RequestID string }
	if json.NewDecoder(bytes.NewReader(m[3])).Decode(&row) != nil || row.AnalyticsContextName != "radio" || len(row.ID) > 128 || sessionFingerprint(strings.ToLower(row.RequestID)) != g.answer {
		return
	}
	g.radio = sessionFingerprint(row.ID)
}

// A button or a short "quieter" can open a fresh TEXT_INPUT while the
// full song downloads. Keep the selection only if the SDK proves that this
// exact transaction was routed to volume. Never assume every input is safe.
func (g *editionGate) volumeEvent(line []byte, now time.Time) {
	m := volumeRow.FindSubmatch(line)
	if m == nil || string(m[2]) != "sdk" || string(m[3]) != "directive_sequencer" {
		return
	}
	action := volumeRoute.FindSubmatch(m[4])
	if action == nil {
		return
	}
	at, err := time.ParseInLocation("2006-01-02 15:04:05.000", string(m[1]), time.UTC)
	if err != nil || at.Before(g.last) || at.After(now.Add(200*time.Millisecond)) || at.After(g.until) {
		return
	}
	if sessionFingerprint(strings.ToLower(string(action[3]))) == g.pending {
		g.last = at
		g.pending = ""
	}
}

func (g *editionGate) bound(path string, req *resumeRequest, now time.Time) bool {
	visit := func(line []byte) {
		if bytes.Contains(line, []byte("] event=track_")) {
			g.radioEvent(line, now)
			return
		}
		if g.pending != "" && bytes.Contains(line, []byte(" via VolumeCapability,")) {
			g.volumeEvent(line, now)
			return
		}
		if !bytes.Contains(line, []byte("] routeDirective (")) {
			return
		}
		m := nativeRouteLine.FindSubmatch(line)
		if m == nil {
			return
		}
		at, err := time.ParseInLocation("2006-01-02 15:04:05.000", string(m[1]), time.UTC)
		if err != nil || at.Before(g.last) || at.After(now.Add(200*time.Millisecond)) {
			return
		}
		route := string(m[2])
		handler := string(m[3])
		if route != "listen.VOICE_INPUT" && route != "alice_request.TEXT_INPUT" && !strings.HasPrefix(route, "audio_play") {
			return
		}
		g.last = at
		digest := ""
		if id := inputRequestID.FindSubmatch(line); id != nil && requestUUID.Match(id[1]) && string(id[1]) != "00000000-0000-0000-0000-000000000000" {
			digest = sessionFingerprint(strings.ToLower(string(id[1])))
		}
		switch route {
		case "listen.VOICE_INPUT", "alice_request.TEXT_INPUT":
			if g.answer != "" && g.voice == g.answer && g.pending == "" && g.play.After(req.at.Add(-500*time.Millisecond)) && at.After(g.play) && handler == "AliceCapability" && digest != "" && digest != g.answer {
				g.lastInput = at
				g.pending = digest
				g.until = at.Add(time.Second)
				g.pendingVoice = route == "listen.VOICE_INPUT"
				if g.pendingVoice {
					g.until = at.Add(8 * time.Second)
				}
				return
			}
			g.pending, g.radio = "", ""
			g.heard, g.voice, g.answer = at, "", ""
			if route == "listen.VOICE_INPUT" && handler == "AliceCapability" {
				g.voice = digest
			}
		default:
			if g.pending != "" {
				// The second request can itself name another song. Preserve
				// its listen event even if the earlier download saw it first.
				g.voice = ""
				if g.pendingVoice && g.pending == digest {
					g.voice, g.heard = g.pending, g.lastInput
				}
			}
			g.pending, g.radio = "", ""
			g.play, g.answer = at, ""
			if handler == "AudioPlayerCapability" && (route == "audio_play.activation" || route == "audio_play") {
				g.answer = digest
			}
		}
	}
	// A spoken request can generate more than 64 KiB before the final
	// event. Read a bounded tail once, then only newly appended lines.
	read := func(cursor *logCursor, file string) bool {
		return cursor.readWindow(file, 512<<10, func(line []byte) bool { visit(line); return true })
	}
	read(&g.previous, path+".1")
	if !read(&g.active, path) || g.pending != "" || g.answer == "" || g.voice != g.answer || g.play.Before(g.heard) {
		return false
	}
	return (req.edition.digest == "" || req.edition.digest == g.answer) &&
		g.heard.Before(req.at.Add(250*time.Millisecond)) && req.at.Sub(g.heard) < 12*time.Second &&
		!g.play.Before(req.at.Add(-500*time.Millisecond)) && !g.play.After(now)
}

func (g *editionGate) try(ctx context.Context, p fullPlayer, c *http.Client, store *indexStore, rooms *musicGroup, native musicTrack, path string) (bool, error) {
	req := p.art.lastSpeech.Load()
	now := time.Now()
	if req == nil || req.edition == nil || !req.at.After(g.consumed) || !recent(now, req.at, 12*time.Second) {
		return false, nil
	}
	// Observe the request even before the player starts. The log may rotate
	// between recognition, the spoken reply and publication of the new ID.
	if !g.bound(path, req, now) || !g.play.After(g.claimed) {
		return false, nil
	}
	if native.quiet() {
		// Never feed an acknowledged play back into the idle fallback while
		// its snapshot is catching up or after the user has paused it.
		if now.Sub(g.play) < time.Second {
			return true, nil
		}
		g.consumed = req.at
		return false, nil
	}
	if native.state == "airplay" || p.art.replacement.Load() != nil || p.art.stopAt.Load() >= req.at.UnixNano() {
		g.consumed = req.at
		return false, nil
	}
	// Give the snapshot time to catch up with audio_play. During this brief
	// window the ordinary ID replacement must not claim the wrong edition.
	if now.Sub(g.play) < 200*time.Millisecond || native.state == "unknown" {
		return true, nil
	}
	radio := native.state == "radio"
	if g.radio != "" && !radio {
		// A radio answer without a corresponding snapshot cannot be paused.
		if now.Sub(g.play) < time.Second {
			return true, nil
		}
		log.Print("Full Music: radio answer without a matching local radio snapshot")
		g.consumed = req.at
		return false, nil
	}
	if radio && (req.song.id == "" || req.edition.digest == "" || native.radio == "" || native.radio != g.radio || native.group != "" || req.edition.everywhere) {
		log.Print("Full Music: keeping radio; no confirmed local song and stream pair")
		g.consumed = req.at
		return false, nil
	}
	if !radio && (native.state != "active" || native.id == "") || native.followerID != "" || native.offsetMS != 0 ||
		(native.group != "") != req.edition.everywhere || native.group != "" && (rooms == nil || len(rooms.Members) < 2) {
		g.consumed = req.at
		return false, nil
	}
	if now.UnixNano() >= p.art.speechIdleUntil.Load() {
		return true, nil
	}
	g.consumed, g.claimed = req.at, g.play
	for _, candidate := range req.edition.candidates {
		if candidate.id == native.id {
			return false, nil
		}
	}
	issued := g.play
	generation := p.interrupts.Load()
	current := func() bool {
		for ctx.Err() == nil && p.interrupts.Load() == generation && p.art.lastSpeech.Load() == req && p.art.stopAt.Load() < req.at.UnixNano() {
			now := time.Now()
			bound := g.bound(path, req, now)
			// Our own pause can produce track_finished on a live stream.
			// Before pausing the source snapshot must still match exactly.
			if !g.play.Equal(issued) || radio && native.radio != g.radio && (g.radio != "" || !p.state().quiet()) {
				return false
			}
			if bound {
				return true
			}
			if g.pending == "" || !now.Before(g.until) || !waitFor(ctx, 40*time.Millisecond) {
				return false
			}
		}
		return false
	}
	lookup, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	var selected publicTitle
	if !radio {
		var ok bool
		selected, ok = publicSong(lookup, c, native.id)
		if !ok || !selected.available || !current() || !sameEditionSource(p.state(), native) {
			return false, nil
		}
		if _, alternate := editionName(selected.songTitle); !alternate {
			return false, nil
		}
	}
	index, err := store.update(lookup, c)
	if err != nil || !current() {
		return false, nil
	}
	var target edition
	if radio {
		// Unlike a song, a radio stream supplies no artist identity. Require
		// the exact unambiguous artist + title in the refreshed dictionary.
		names := store.names.Load()
		if names == nil || names.phrases[req.song.key] != req.song {
			return false, nil
		}
		for _, e := range req.edition.candidates {
			if e.id == req.song.id {
				target = e
				break
			}
		}
	} else {
		target, _ = req.edition.choose(native.id, selected.songTitle, *index)
	}
	if target.id == "" {
		return false, nil
	}
	rec := (*index)[target.id]
	track := musicTrack{state: "active", group: native.group, id: target.id}
	if virtualSong(target.id) {
		// A catalog refresh can remove or rename a virtual recording.
		names := store.names.Load()
		if names == nil || !names.originals.contains(target) {
			return false, nil
		}
	} else {
		original, ok := publicSong(lookup, c, target.id)
		if !ok {
			return false, nil
		}
		fresh := editionBook{}
		fresh.add(target.id, original.songTitle)
		if !fresh.contains(target) {
			return false, nil
		}
		track.cover = coverAddress(original.Cover)
		if rec.url == "" {
			rec = originalRecording(lookup, c, target.id)
		}
	}
	if rec.url == "" || !current() || !sameEditionSource(p.state(), native) {
		return false, nil
	}
	if radio {
		log.Printf("Full Music: preparing exact track %s instead of radio", target.id)
	} else {
		log.Printf("Full Music: preparing full track %s for alternate %s", target.id, native.id)
	}
	plan := recoveryPlan{index: index, recording: rec, current: current, source: native, deadline: req.at.Add(25 * time.Second)}
	err = p.replaceSelection(ctx, c, store, track, rooms, nil, &plan)
	if native.group == "" && !plan.startedPlayback && err == nil && ctx.Err() == nil {
		log.Printf("Full Music: track %s: selection changed before handoff", target.id)
	}
	return true, err
}
func sameEditionSource(t, source musicTrack) bool {
	if source.state == "radio" {
		return source.radio != "" && t == source
	}
	return t.state == "active" && t.id == source.id && t.group == source.group && t.followerID == "" && t.offsetMS == source.offsetMS
}

// A stop saves the actual recording, not the edition still in the vendor
// queue. Only a positive resume of that same queue can reuse a solo offset.
func (g *musicGroup) resumeEdition(ctx context.Context, p fullPlayer, c *http.Client, store *indexStore, native musicTrack, path string) (bool, error) {
	mark := g.bookmark
	if !mark.solo || mark.queueID == "" || native.state != "active" || native.id != mark.queueID || native.group != "" || native.followerID != "" {
		return false, nil
	}
	var input playerInputLog
	req := input.latest(path, p.art, time.Now())
	if !req.play || req.everywhere || !req.at.After(mark.at) || !recent(time.Now(), req.at, 12*time.Second) {
		return false, nil
	}
	used := p.art.claimedResume.Load()
	if req.at.UnixNano() <= used || !p.art.claimedResume.CompareAndSwap(used, req.at.UnixNano()) {
		return false, nil
	}
	current := func() bool {
		latest := input.latest(path, p.art, time.Now())
		return ctx.Err() == nil && latest.play && !latest.everywhere && latest.at.Equal(req.at) && p.art.stopAt.Load() < req.at.UnixNano()
	}
	if !current() {
		return false, nil
	}
	lookup, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	index, err := store.update(lookup, c)
	if err != nil {
		return false, nil
	}
	rec := pinnedRecording(lookup, c, *index, mark.id)
	if rec.url == "" || rec != g.cachedRecording || !current() || !sameEditionSource(p.state(), native) {
		return false, nil
	}
	track := musicTrack{state: "active", id: mark.id, cover: mark.cover}
	plan := recoveryPlan{index: index, recording: rec, source: native, current: current, resume: mark, deadline: req.at.Add(25 * time.Second)}
	return true, p.replaceSelection(ctx, c, store, track, g, nil, &plan)
}

// Resolve a bookmark or an authenticated group selection. Callers must
// match the pinned revision before using the file. Supplemental recordings
// never enter the index used for automatic replacements.
func pinnedRecording(ctx context.Context, c *http.Client, index trackIndex, id string) recording {
	if rec, ok := index[id]; ok {
		return rec
	}
	if _, ok := unavailableTitles[id]; ok && c != nil {
		return originalRecording(ctx, c, id)
	}
	return recording{}
}
