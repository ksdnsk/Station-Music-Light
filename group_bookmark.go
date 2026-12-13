package main

import "time"

// A frozen position in the replacement, independent of Quasar's paused queue.
// A fresh request for the same title must not be mistaken for "continue".
type groupBookmark struct {
	queueID, cover string // alternate still in the paused local queue, and full cover
	id             string
	at             time.Time
	offset, native time.Duration
	solo           bool // stopped local replacement
	promotion      bool
	transferred    bool   // authoritative playhead obtained from the old leader
	session        string // native group in which this position was frozen
}

func pcmDuration(n int64) time.Duration {
	return time.Duration(n) * time.Second / time.Duration(bytesPerSecond)
}

func (b groupBookmark) position(t musicTrack, resumeAt int64, now time.Time) (time.Duration, string, bool) {
	age := now.Sub(b.at)
	if b.id == "" || t.id != b.id || (t.group == "" && (b.promotion || (b.session == "" && !b.solo))) || age < 0 {
		return 0, "", false
	}
	if b.promotion {
		return b.offset, "solo replacement", age < 45*time.Second
	}
	if resumeAt == freshSelection {
		return 0, "", false
	}
	resume := time.Unix(0, resumeAt)
	explicit := resume.After(b.at) && !resume.After(now) && now.Sub(resume) < 45*time.Second
	nearNative := t.offsetMS > 0 && (time.Duration(t.offsetMS)*time.Millisecond-b.native).Abs() < 1500*time.Millisecond
	// A former follower can resume its *own* dormant native queue. Its
	// nonzero offset is not the old leader's pause position. A fresh request
	// with zero offset still needs an explicit play intent to seek.
	if explicit || nearNative || (b.transferred && t.offsetMS > 0 && t.offsetMS < 20*60*1000) {
		return b.offset, "stopped replacement", true
	}
	return 0, "", false
}

// A new zero-offset selection of a previously stopped title is not a resume.
// A real pause measurement can locate its handoff; decoder startup time cannot.
func (b groupBookmark) handoff(t musicTrack, resumeAt int64, now time.Time, pos time.Duration, source string) (time.Duration, string) {
	if offset, reason, ok := b.position(t, resumeAt, now); ok {
		return offset, reason
	}
	if b.id != "" && b.id == t.id && !b.promotion && t.offsetMS == 0 && source == "estimated" {
		return 0, "fresh selection"
	}
	return pos, source
}

func (g *musicGroup) forgetRecording() {
	g.cachedDuration = 0
	if g.cached != nil {
		g.cached.Close()
		g.cached = nil
	}
}
func (g *musicGroup) expireRecording(t musicTrack, now time.Time) {
	b := g.bookmark
	if b.id == "" || (b.promotion && now.Sub(b.at) > 45*time.Second) || (t.id != "" && t.id != b.id) || (t.followerID != "" && (t.followerID != b.id || t.group != b.session)) {
		g.forgetRecording()
		g.bookmark = groupBookmark{}
		return
	}
	// Release tmpfs space; the small stopped playhead remains until another
	// selection, catalog revision or service restart invalidates it.
	if now.Sub(b.at) > 15*time.Minute {
		g.forgetRecording()
	}
}
