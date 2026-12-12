package main

import (
	"bytes"
	"context"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A follower's short command can go to the master, then come back to the
// original follower. The request ID survives both hops. Never undo that echo
// on the speaker where the shortcut was spotted.
var (
	volumeRow    = regexp.MustCompile(`^\[\d+:\d+\] \[([^\]]+)\] \[([a-z_]+)\] \[info\] \[([a-z_]+)\.cpp:\d+\] (.+)$`)
	volumeRoute  = regexp.MustCompile(`^routeDirective \([^)]+\)(sound_louder|sound_quiter|sound_set_level)\.(command|activation) via VolumeCapability, vins=([0-9a-fA-F-]{36})(?:[, ]|$)`)
	volumeRemote = regexp.MustCompile(`^Handling directive: (sound_louder|sound_quiter|sound_set_level) from: \S+`)
	volumeChange = regexp.MustCompile(`^onVolumeChanged: platformVolume: (\d{1,2}), source: (\w+), stream: MEDIA, isMuted: ([01]), requestId: ?([0-9a-fA-F-]*)(?:[, ]|$)`)
)

type volumeEcho struct {
	volumeNotice
	before, after int
}
type volumeGuard struct {
	since, lastChange              time.Time
	level                          int // -1 until synchronized
	changes                        uint64
	spot, remote, origin, incoming volumeIntent
	sent                           string
	pending                        []volumeEcho
}

func recent(now, then time.Time, limit time.Duration) bool {
	return !then.IsZero() && !now.Before(then) && now.Sub(then) <= limit
}
func (v *volumeGuard) observe(line []byte, now time.Time, track func() musicTrack) {
	if !bytes.Contains(line, []byte("sound_")) && !bytes.Contains(line, []byte("onVolumeChanged:")) && !bytes.Contains(line, []byte("Command phrase spotted:")) {
		return
	}
	m := volumeRow.FindSubmatch(line)
	if m == nil {
		return
	}
	at, err := time.ParseInLocation("2006-01-02 15:04:05.000", string(m[1]), time.UTC)
	if err != nil || !at.After(v.since) || !recent(now, at, volumeWindow) {
		return
	}
	msg := string(m[4])
	switch string(m[2]) + "/" + string(m[3]) {
	case "sdk/command_spotter_capability":
		if phrase, ok := strings.CutPrefix(msg, "Command phrase spotted: "); ok {
			v.spot = volumeIntent{at: at, action: volumeAction(commandPhrase(phrase))}
		}
	case "glagol_endpoint_protocol/endpoint_protocol_handler":
		if x := volumeRemote.FindStringSubmatch(msg); x != nil {
			v.remote = volumeIntent{at: at, action: x[1]}
		}
	case "sdk/directive_sequencer":
		x := volumeRoute.FindStringSubmatch(msg)
		if x == nil {
			return
		}
		id := volumeFingerprint(x[3])
		if id == "" {
			return
		}
		routed := volumeIntent{at, x[1], id}
		if v.remote.action == x[1] && recent(at, v.remote.at, 120*time.Millisecond) {
			v.remote = volumeIntent{}
			if v.origin.request != id {
				v.incoming = routed
			}
			return
		}
		// The master routes the same incoming request once per endpoint.
		if v.incoming.request == id || v.origin.request == id {
			return
		}
		v.incoming = volumeIntent{}
		if x[2] == "command" {
			// Luna can publish the spotter just after the SDK route was logged.
			if v.spot.action != x[1] || !(recent(at, v.spot.at, volumeWindow) || recent(v.spot.at, at, 100*time.Millisecond)) {
				return
			}
			v.spot = volumeIntent{}
			v.sent = ""
			routed.action = "shortcut"
		}
		v.origin = routed
	case "volume/volume_capability":
		if !strings.HasPrefix(msg, "onVolumeChanged:") || !strings.Contains(msg, ", stream: MEDIA,") {
			return
		}
		v.changes++
		v.lastChange = at
		prior := v.pending
		v.pending = nil
		before := v.level
		v.level = -1
		incoming := v.incoming
		v.incoming = volumeIntent{}
		v.remote = volumeIntent{}
		x := volumeChange.FindStringSubmatch(msg)
		if x == nil || x[3] != "0" {
			return
		}
		steps, _ := strconv.Atoi(x[1])
		if steps > 20 {
			return
		}
		v.level = steps * 5
		if x[2] != "voice" || incoming.request == "" {
			return
		}
		if !recent(at, incoming.at, 180*time.Millisecond) || incoming.request != volumeFingerprint(x[4]) {
			log.Print("Full Music: remote volume kept (firmware request mismatch)")
			return
		}
		if before < 0 || before == v.level {
			log.Print("Full Music: remote volume kept (prior level unknown or equal)")
			return
		}
		delta := v.level - before
		if (incoming.action == "sound_louder" && (delta <= 0 || delta > 10)) || (incoming.action == "sound_quiter" && (delta >= 0 || delta < -10)) {
			return
		}
		t := track()
		if t.group == "" || t.id == "" {
			log.Print("Full Music: remote volume kept (no active route)")
			return
		}
		if len(prior) > 0 {
			last := prior[len(prior)-1]
			if last.session == t.group && last.track == t.id && recent(at, last.at, volumeWindow) && last.after == before {
				v.pending = prior[max(0, len(prior)-volumeBurst+1):]
			}
		}
		v.pending = append(v.pending, volumeEcho{volumeNotice{at, t.group, t.id, incoming.request}, before, v.level})
	}
}

func (v *volumeGuard) announce(now time.Time, intent *volumeIntent, track func() musicTrack) *volumeNotice {
	x := v.origin
	if x.request == "" || x.request == v.sent || !recent(now, x.at, volumeWindow) {
		return nil
	}
	if x.action != "shortcut" && (intent == nil || intent.action != x.action || intent.request != x.request || !recent(now, intent.at, 2*time.Second)) {
		return nil
	}
	v.sent = x.request
	t := track()
	if t.group == "" || t.id == "" {
		return nil
	}
	return &volumeNotice{now, t.group, t.id, x.request}
}

// A local button or mixer change can fall in a gap when maind.log rotates.
// Synchronize the baseline while the route is quiet, never by inferring a
// value from a later voice event or from a different station.
func (v *volumeGuard) refreshLevel(parent context.Context, mixer luna, drain func()) {
	busy := func() bool {
		now := time.Now()
		return len(v.pending) != 0 || recent(now, v.incoming.at, volumeWindow) || recent(now, v.remote.at, volumeWindow) || recent(now, v.origin.at, volumeWindow) || recent(now, v.lastChange, volumeWindow)
	}
	if busy() {
		return
	}
	changes, since := v.changes, v.since
	ctx, cancel := context.WithTimeout(parent, 180*time.Millisecond)
	defer cancel()
	level, ok := mixer.level(ctx)
	if !ok {
		return
	}
	drain()
	if !busy() && v.since == since && v.changes == changes {
		v.level = level
	}
}

func (v *volumeGuard) reconcile(ctx context.Context, now time.Time, proofs *volumeHistory, mixer luna, track func() musicTrack, drain func()) {
	if len(v.pending) == 0 {
		return
	}
	e := v.pending[len(v.pending)-1]
	if !recent(now, e.at, volumeWindow) {
		if e.request != "" {
			log.Print("Full Music: remote volume kept (no timely match)")
		}
		v.pending = nil
		return
	}
	if !proofs.confirms(now, e.volumeNotice) {
		return
	}
	// Only fold contiguous, individually confirmed changes on this route. A
	// newer button or an unconfirmed room/group request breaks the chain.
	for i := len(v.pending) - 2; i >= 0; i-- {
		prev := v.pending[i]
		if !proofs.confirms(now, prev.volumeNotice) {
			if recent(now, prev.at, 200*time.Millisecond) {
				return
			}
			break
		}
		e.before = prev.before
	}
	// The first GET can still expose the previous level. Re-read only
	// while the request is fresh and the log still reports the same change.
	// Never repeat a write or replace a new local level.
	if e.before == e.after {
		v.pending = nil
		return
	}
	changed := v.changes
	ctx, cancel := context.WithDeadline(ctx, e.at.Add(volumeWindow))
	defer cancel()
	actual, ok := mixer.level(ctx)
	if (!ok || actual == e.before) && recent(time.Now(), e.at, 400*time.Millisecond) {
		return
	}
	if !ok || actual != e.after {
		v.pending = nil
		log.Print("Full Music: remote volume kept (level not confirmed)")
		return
	}
	drain()
	if changed != v.changes {
		return
	}
	v.pending = nil
	t := track()
	if t.group != e.session || t.id != e.track {
		log.Print("Full Music: remote volume kept (route changed)")
		return
	}
	if v.level != e.after || !recent(time.Now(), e.at, volumeWindow) {
		return
	}
	v.level = -1
	if mixer.setLevel(ctx, e.before) {
		log.Print("Full Music: local volume restored after forwarded voice command")
		v.level = e.before
	} else {
		log.Print("Full Music: local volume restore not confirmed")
	}
}
