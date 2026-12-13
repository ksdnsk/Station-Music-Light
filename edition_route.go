package main

import (
	"bytes"
	"context"
	"log"
	"net/http"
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
}

func (g *editionGate) bound(path string, req *resumeRequest, now time.Time) bool {
	visit := func(line []byte) {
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
			g.heard, g.voice, g.answer = at, "", ""
			if route == "listen.VOICE_INPUT" && handler == "AliceCapability" {
				g.voice = digest
			}
		default:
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
	if !read(&g.active, path) || g.answer == "" || g.voice != g.answer || g.play.Before(g.heard) {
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
	if native.state == "airplay" || p.art.replacement.Load() != nil || p.art.volumeAt.Load() >= req.at.UnixNano() || p.art.stopAt.Load() >= req.at.UnixNano() {
		g.consumed = req.at
		return false, nil
	}
	// Give the snapshot time to catch up with audio_play. During this brief
	// window the ordinary ID replacement must not claim the wrong edition.
	if now.Sub(g.play) < 200*time.Millisecond || native.state == "unknown" {
		return true, nil
	}
	if native.state != "active" || native.id == "" || native.followerID != "" || native.offsetMS != 0 ||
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
		now := time.Now()
		return ctx.Err() == nil && p.interrupts.Load() == generation && p.art.lastSpeech.Load() == req && p.art.stopAt.Load() < req.at.UnixNano() && p.art.volumeAt.Load() < req.at.UnixNano() &&
			g.bound(path, req, now) && g.play.Equal(issued)
	}
	lookup, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	selected, ok := publicSong(lookup, c, native.id)
	if !ok || !selected.available || !current() || !sameEditionSource(p.state(), native) {
		return false, nil
	}
	if _, alternate := editionName(selected.songTitle); !alternate {
		return false, nil
	}
	index, err := store.update(lookup, c)
	if err != nil || !current() {
		return false, nil
	}
	target, ok := req.edition.choose(native.id, selected.songTitle, *index)
	if !ok {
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
	log.Printf("Full Music: preparing full track %s for alternate %s", target.id, native.id)
	plan := recoveryPlan{index: index, recording: rec, current: current, source: native, deadline: req.at.Add(25 * time.Second)}
	return true, p.replaceSelection(ctx, c, store, track, rooms, nil, &plan)
}
func sameEditionSource(t, source musicTrack) bool {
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
	rec := resumeRecording(lookup, c, *index, mark.id)
	if rec.url == "" || rec != g.cachedRecording || !current() || !sameEditionSource(p.state(), native) {
		return false, nil
	}
	track := musicTrack{state: "active", id: mark.id, cover: mark.cover}
	plan := recoveryPlan{index: index, recording: rec, source: native, current: current, resume: mark, deadline: req.at.Add(25 * time.Second)}
	return true, p.replaceSelection(ctx, c, store, track, g, nil, &plan)
}

// Revalidate a known bookmark without ever adding supplemental IDs to
// the automatic native replacement index. The caller pins its revision.
func resumeRecording(ctx context.Context, c *http.Client, index trackIndex, id string) recording {
	if rec, ok := index[id]; ok {
		return rec
	}
	if _, ok := unavailableTitles[id]; ok && c != nil {
		return originalRecording(ctx, c, id)
	}
	return recording{}
}
