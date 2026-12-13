package main

import (
	"context"
	"strings"
	"sync/atomic"
	"time"
)

// A radio pause leaves Quasar's station list selected. Start a music queue
// with a different studio title instead. Use only bundled, normalized words
// for q cli, never a transcript or text downloaded from a catalog.
func radioNextCommand(id string) string {
	current := unavailableTitles[id]
	artists := credits(current)
	if artists == "" {
		return "включи мою волну"
	}
	title, _ := editionName(current)
	// Prefer a short title; break ties independently of map order.
	var best string
	for name, items := range regularEditions {
		if name == title || len(name) > 120 {
			continue
		}
		if best != "" && (len(name) > len(best) || len(name) == len(best) && name >= best) {
			continue
		}
		for _, song := range items {
			if song.artists == artists && song.id != id {
				best = name
				break
			}
		}
	}
	artist, _, _ := strings.Cut(artists, "\t")
	if best == "" {
		return "включи песни исполнителя " + artist
	}
	return "включи группу " + artist + " песня " + best
}

// This controller exists only during a local song rendered over a mistaken
// radio reply. A spoken Alice request is already on its way to the radio;
// only a successful Luna cancellation authorizes a substitute request.
type radioControl struct {
	active  func() bool
	claimed atomic.Pointer[radioNext]
}
type radioNext struct {
	at      time.Time
	request string
}

func (c *radioControl) claim(parent context.Context, runtime luna, phase, id, text string) bool {
	switch commandPhrase(text) {
	case "дальше", "следующая песня", "следующий трек":
	default:
		return false
	}
	if !requestUUID.MatchString(id) || id == "00000000-0000-0000-0000-000000000000" {
		return false
	}
	digest := sessionFingerprint(strings.ToLower(id))
	if last := c.claimed.Load(); last != nil && last.request == digest {
		return true
	}
	if (phase != "listening" && phase != "recognition" && phase != "busy") || !c.active() {
		return false
	}
	ctx, cancel := context.WithTimeout(parent, 270*time.Millisecond)
	defer cancel()
	if runtime.post(ctx, "/command/cancel", map[string]string{"request_id": id}, nil) != nil {
		return false
	}
	c.claimed.Store(&radioNext{at: time.Now(), request: digest})
	return true
}
