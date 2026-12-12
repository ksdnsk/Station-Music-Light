package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// Inspired by Diramix/FckCensor-YAM and Hazzz895/FckCensor. Build a reverse
// index locally: no transcript, account data or runtime token goes to a catalog.
//
//go:embed recovery_titles.json
var recoveryTitles []byte

type songTitle struct {
	Title, Version string
	Artists        []struct{ Name string }
	Cover          string `json:"coverUri"`
}

var unavailableTitles = func() map[string]songTitle {
	var result map[string]songTitle
	if err := json.Unmarshal(recoveryTitles, &result); err != nil {
		panic(err)
	}
	return result
}()

func virtualSong(id string) bool {
	return len(id) == 15 && strings.HasPrefix(id, "600000001") && numericID.MatchString(id)
}

type songRef struct{ id, key string } // generated catalog key, never the received transcript
type recoveryIndex map[string]songRef

func songWords(s string) string {
	return strings.ReplaceAll(normalizedWords(s), "ё", "е")
}

// Require a performer and a complete title, including the edition. Index
// only exact word sequences, never a substring or a fuzzy best guess.
func (idx recoveryIndex) add(id string, song songTitle) {
	if !numericID.MatchString(id) || len(song.Title) > 240 || len(song.Version) > 120 || len(song.Artists) > 8 || strings.Contains(song.Title, "*") {
		return
	}
	title := songWords(song.Title)
	if title == "" {
		return
	}
	if song.Version != "" {
		version := songWords(song.Version)
		if version == "" {
			return
		}
		title += " " + version
	}
	var artists []string
	for _, a := range song.Artists {
		if len(a.Name) > 120 {
			return
		}
		name := songWords(a.Name)
		if name == "" {
			return
		}
		artists = append(artists, name)
	}
	if len(artists) > 1 {
		artists = append(artists, strings.Join(artists, " и "))
	}
	for _, artist := range artists {
		for _, key := range []string{artist + " " + title, title + " " + artist, title + " от " + artist, title + " группы " + artist} {
			if prev, seen := idx[key]; seen && prev.id != id {
				idx[key] = songRef{} // ambiguity is sticky regardless of iteration order
			} else {
				idx[key] = songRef{id, key}
			}
		}
	}
}

func (a *nativeArtwork) requestedSong(text string) songRef {
	if store := a.library.Load(); store != nil && a.replacement.Load() == nil {
		if names := store.names.Load(); names != nil {
			return names.match(text)
		}
	}
	return songRef{}
}

func (idx recoveryIndex) match(text string) songRef {
	phrase := strings.TrimPrefix(songWords(text), "алиса ")
	verb, query, ok := strings.Cut(phrase, " ")
	if !ok || (verb != "включи" && verb != "поставь" && verb != "сыграй") {
		return songRef{}
	}
	query = strings.TrimSuffix(query, " пожалуйста")
	for _, prefix := range []string{"песню ", "трек ", "композицию "} {
		if rest, ok := strings.CutPrefix(query, prefix); ok {
			query = rest
			break
		}
	}
	return idx[query]
}

// The embedded names are hints only. Recheck availability and identity
// with a public numeric ID, and reject a missing flag or a different edition.
func verifySong(ctx context.Context, c *http.Client, ref songRef) (string, bool) {
	if !numericID.MatchString(ref.id) {
		return "", false
	}
	r, err := publicGet(ctx, c, "https://api.music.yandex.net/tracks/"+ref.id)
	if err != nil {
		return "", false
	}
	defer r.Body.Close()
	b, err := readAllLimited(r.Body, 128<<10)
	var doc struct {
		Result []struct {
			songTitle
			ID        json.RawMessage
			Type      string
			Available *bool
		}
	}
	if err != nil || json.Unmarshal(b, &doc) != nil || len(doc.Result) != 1 {
		return "", false
	}
	t := doc.Result[0]
	if catalogID(t.ID) != ref.id || t.Type != "music" || t.Available == nil || *t.Available {
		return "", false
	}
	idx := recoveryIndex{}
	idx.add(ref.id, t.songTitle)
	return coverAddress(t.Cover), idx[ref.key] == ref
}

func originalRecording(ctx context.Context, c *http.Client, id string) recording {
	r, err := publicGet(ctx, c, originalCatalog)
	if err != nil {
		return recording{}
	}
	defer r.Body.Close()
	data, err := readAllLimited(r.Body, 4<<20)
	if err != nil {
		return recording{}
	}
	index, _, _ := parseCatalog(data, true)
	return index[id]
}

// A named fallback is a one-shot, local selection. If Alice started any
// player, a later pause must not resurrect the old request.
type recoveryGate struct{ consumed time.Time }

func (g *recoveryGate) ready(art *nativeArtwork, t musicTrack, now time.Time, idle func() bool) *resumeRequest {
	req := art.lastSpeech.Load()
	if req == nil || req.song.id == "" || !req.at.After(g.consumed) {
		return nil
	}
	if !t.quiet() || art.replacement.Load() != nil || art.volumeAt.Load() >= req.at.UnixNano() || !recent(now, req.at, 8*time.Second) {
		g.consumed = req.at
		return nil
	}
	if now.Sub(req.at) < 1500*time.Millisecond || now.UnixNano() >= art.speechIdleUntil.Load() || !idle() {
		return nil
	}
	g.consumed = req.at
	return req
}

type recoveryPlan struct {
	index         *trackIndex
	recording     recording
	current, idle func() bool
	started       func()
}

func (p fullPlayer) recoverSong(ctx context.Context, c *http.Client, store *indexStore, group *musicGroup, req *resumeRequest, idle func() bool) error {
	generation := p.interrupts.Load()
	current := func() bool {
		now := time.Now()
		return ctx.Err() == nil && p.art.lastSpeech.Load() == req && p.interrupts.Load() == generation &&
			p.art.volumeAt.Load() < req.at.UnixNano() && recent(now, req.at, 20*time.Second) && now.UnixNano() < p.art.speechIdleUntil.Load()
	}
	if !current() || !p.state().quiet() || !idle() {
		return nil
	}
	lookup, cancel := context.WithDeadline(ctx, req.at.Add(12*time.Second))
	defer cancel()
	index, err := store.update(lookup, c)
	names := store.names.Load()
	ref := req.song
	if err != nil || names == nil || ref.id == "" || (*names)[ref.key] != ref || !current() {
		return nil
	}
	rec := (*index)[ref.id]
	track := musicTrack{state: "active", id: ref.id}
	if !virtualSong(ref.id) {
		cover, ok := verifySong(lookup, c, ref)
		if !ok || !current() {
			return nil
		}
		track.cover = cover
		if rec.url == "" {
			rec = originalRecording(lookup, c, ref.id)
		}
	}
	if rec.url == "" || !current() || !p.state().quiet() || !idle() {
		return nil
	}
	plan := recoveryPlan{index: index, recording: rec, current: current, idle: idle, started: func() {
		group.resumePolicy.localChoice = time.Now()
	}}
	// Share the normal file, duration, decoder, lights and transport path,
	// but no old playhead or group reservation belongs to this title.
	return p.replaceSelection(ctx, c, store, track, nil, nil, &plan)
}
