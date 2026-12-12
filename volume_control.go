package main

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// A normal Alice request has a cancellable final transcript. Prefer stopping
// it before MultiroomPreprocessor fans out. A local command spotter has no
// cancellable request. A successful cancel can also race an existing directive:
// leave that action to the firmware and the matching peer notices above.
type volumeControl struct {
	mixer            luna
	track            func() musicTrack
	generation       atomic.Uint64
	routed           atomic.Pointer[volumeIntent]
	intent, shortcut atomic.Pointer[volumeIntent]
	seen             map[string]time.Time // accessed only by the speech reader
	mu               sync.Mutex
	pending          *localStep
}
type localStep struct {
	at             time.Time
	version        uint64
	session, track string
	before, after  int
}

func (c *volumeControl) heard(ctx context.Context, runtime luna, now time.Time, source, phase, id, text string) {
	action := volumeAction(commandPhrase(text))
	if source == "command" {
		c.shortcut.Store(&volumeIntent{at: now, action: action})
		return
	}
	request := volumeFingerprint(id)
	if request == "" || (phase != "recognition" && phase != "listening" && phase != "busy" && phase != "speaking") {
		return
	}
	if c.seen == nil {
		c.seen = make(map[string]time.Time)
	}
	for key, at := range c.seen {
		if !recent(now, at, 30*time.Second) {
			delete(c.seen, key)
		}
	}
	if _, duplicate := c.seen[request]; duplicate || len(c.seen) >= 64 {
		return
	}
	c.seen[request] = now
	intent := volumeIntent{now, action, request}
	c.intent.Store(&intent)
	if phase != "speaking" {
		c.claim(ctx, runtime, id, intent)
	}
}

func (c *volumeControl) claim(parent context.Context, runtime luna, id string, intent volumeIntent) {
	if intent.action != "sound_louder" && intent.action != "sound_quiter" {
		return
	}
	if routed := c.routed.Load(); routed != nil && routed.request == intent.request {
		return
	}
	if !c.mu.TryLock() {
		return
	}
	defer c.mu.Unlock()
	t := c.track()
	if t.group == "" || t.id == "" {
		return
	}
	version := c.generation.Load()
	ctx, cancel := context.WithTimeout(parent, 270*time.Millisecond)
	defer cancel()
	before, ok := c.mixer.level(ctx)
	if !ok || version != c.generation.Load() {
		return
	}
	if runtime.post(ctx, "/command/cancel", map[string]string{"request_id": id}, nil) != nil {
		return
	}
	// Fold successive successful claims only while no native input has
	// intervened. A refused claim remains entirely with the firmware.
	base := before
	if prev := c.pending; prev != nil && prev.version == version && prev.session == t.group && prev.track == t.id && prev.before == before && recent(time.Now(), prev.at, volumeWindow) {
		base = prev.after
	}
	after := min(100, (base/10+1)*10)
	if intent.action == "sound_quiter" {
		after = max(0, ((base-1)/10)*10)
	}
	c.pending = nil
	if before != after {
		c.pending = &localStep{time.Now(), version, t.group, t.id, before, after}
	}
}
func (c *volumeControl) apply(parent context.Context, now time.Time, drain func()) (int, bool) {
	if !c.mu.TryLock() {
		return 0, false
	}
	defer c.mu.Unlock()
	step := c.pending
	if step == nil || now.Sub(step.at) < 320*time.Millisecond {
		return 0, false
	}
	c.pending = nil
	if !recent(now, step.at, volumeWindow) || step.version != c.generation.Load() {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(parent, 350*time.Millisecond)
	defer cancel()
	level, ok := c.mixer.level(ctx)
	if !ok || level != step.before {
		return 0, false
	}
	drain()
	t := c.track()
	if t.group != step.session || t.id != step.track {
		return 0, false
	}
	if step.version != c.generation.Load() || !recent(time.Now(), step.at, volumeWindow) {
		return 0, false
	}
	if !c.mixer.setLevel(ctx, step.after) {
		return -1, true
	}
	log.Print("Full Music: voice volume applied locally")
	return step.after, true
}
