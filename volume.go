package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Only the station that actually heard a complete, unqualified request can
// mark it local. Named rooms, "везде", other skills and titles stay native.
func volumeAction(phrase string) string {
	switch phrase {
	case "громче", "погромче", "сделай громче", "сделай погромче", "прибавь громкость", "увеличь громкость", "прибавь звук", "сделай музыку громче", "сделай громче музыку", "добавь громкость", "добавь громкости", "добавь звука", "увеличь звук":
		return "sound_louder"
	case "тише", "потише", "сделай тише", "сделай потише", "убавь громкость", "уменьши громкость", "убавь звук", "сделай музыку тише", "сделай тише музыку", "убавь громкости", "убавь звука", "уменьши звук":
		return "sound_quiter" // Quasar spelling
	}
	if levelPhrase.MatchString(phrase) {
		return "sound_set_level"
	}
	return ""
}

var levelPhrase = regexp.MustCompile(`^(?:(?:поставь|сделай|установи) )?громкость (?:на )?(?:[0-9]|10|ноль|один|одну|два|две|три|четыре|пять|шесть|семь|восемь|девять|десять|минимум|максимум|(?:[0-9]{1,2}|100) процент(?:а|ов)?)$`)

var requestUUID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$`)

func volumeFingerprint(id string) string {
	if !requestUUID.MatchString(id) || id == "00000000-0000-0000-0000-000000000000" {
		return ""
	}
	return sessionFingerprint("volume:" + strings.ToLower(id))
}

type volumeIntent struct {
	at              time.Time
	action, request string
}
type volumeNotice struct {
	at                      time.Time
	session, track, request string
}

const volumeWindow = 900 * time.Millisecond

// Two consecutive voice requests can arrive in one log read. TLS sessions
// need not finish in order; retain only a small, short-lived set of proofs.
const volumeBurst = 8

type volumeHistory struct {
	mu      sync.Mutex
	entries [volumeBurst]volumeNotice
	next    int
}

func (h *volumeHistory) remember(n volumeNotice) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries[h.next] = n
	h.next = (h.next + 1) % len(h.entries)
}
func (h *volumeHistory) confirms(now time.Time, e volumeNotice) bool {
	if !recent(now, e.at, volumeWindow) {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, n := range h.entries {
		if n.request == e.request && n.session == e.session && n.track == e.track && recent(now, n.at, volumeWindow) {
			return true
		}
	}
	return false
}

// A notice does not change anything by itself. Each recipient must also see
// the same incoming firmware directive and its own voice-sourced MEDIA change.
func (g *musicGroup) announceLocal(ctx context.Context, n volumeNotice) {
	ctx, cancel := context.WithTimeout(ctx, 450*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for _, host := range g.Members {
		if !g.peer(host) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := tls.Dialer{Config: g.tls, NetDialer: &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(g.Self)}}}
			c, err := d.DialContext(ctx, "tcp4", net.JoinHostPort(host, offerPort))
			if err != nil {
				return
			}
			defer c.Close()
			until, _ := ctx.Deadline()
			c.SetDeadline(until)
			_ = sendGroup(c, groupMessage{Op: "local-volume", Track: n.track, Session: n.session, VolumeRequest: n.request})
		}()
	}
	wg.Wait()
}

// Use the logical volume. Writing ALSA directly would make the next button
// jump back to Quasar's previous level. Never pass a runtime token to a peer.
func (l luna) localMixer() (luna, bool) {
	u, e := url.Parse(l.url)
	if e != nil || l.client == nil || u.Scheme != "http" || u.User != nil || u.Path != "/api/runtime/airplay.music-light" || u.RawQuery != "" || u.Fragment != "" {
		return luna{}, false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !ip.IsLoopback() {
		return luna{}, false
	}
	return luna{url: "http://" + u.Host, client: l.client}, true
}
func (m luna) level(ctx context.Context) (int, bool) {
	var r struct {
		Percent *int `json:"percent"`
	}
	if m.request(ctx, "GET", "/api/volume", nil, &r) != nil || r.Percent == nil || *r.Percent < 0 || *r.Percent > 100 || *r.Percent%5 != 0 {
		return 0, false
	}
	return *r.Percent, true
}

func (m luna) setLevel(ctx context.Context, level int) bool {
	var applied struct {
		Percent *int `json:"percent"`
	}
	return m.post(ctx, "/api/volume/set", map[string]int{"percent": level}, &applied) == nil && applied.Percent != nil && *applied.Percent == level
}

func (p fullPlayer) volumeTrack() musicTrack {
	if airplayPlaying(airplayLockPath) {
		return musicTrack{}
	}
	if t := p.art.replacement.Load(); t != nil {
		return *t
	}
	t := p.state()
	if t.state != "active" || t.group == "" {
		return musicTrack{}
	}
	b, err := os.ReadFile("/proc/asound/card0/pcm0p/sub0/status")
	if err != nil || !bytes.HasPrefix(b, []byte("state: RUNNING\n")) {
		return musicTrack{}
	}
	if t.followerID != "" {
		if p.art.rooms == nil || !p.art.rooms.peer(t.leader) {
			return musicTrack{}
		}
		t.id = t.followerID
	}
	return t
}

func (g *musicGroup) watchVolume(ctx context.Context, p fullPlayer, path string) {
	mixer, ok := p.art.volumeAPI.localMixer()
	if !ok {
		return
	}
	// A stale PLAYING snapshot plus a system chime isn't a running group.
	// Read every heartbeat with the same cursor as the volume events; the
	// last 64 KiB alone need not contain the latest (~15 s) heartbeat.
	var heartbeat atomic.Pointer[followerPlayback]
	track := func() musicTrack {
		t := p.volumeTrack()
		if t.followerID != "" {
			follower := heartbeat.Load()
			if follower == nil || !follower.live(t.followerID, time.Now()) {
				info, err := os.Stat("/tmp/directiveSequencerState.proto")
				if err != nil || !recent(time.Now(), info.ModTime(), 35*time.Second) || (follower != nil && !follower.updated.Before(info.ModTime())) {
					return musicTrack{}
				}
			}
		}
		return t
	}
	control := &volumeControl{mixer: mixer, track: track}
	v := volumeGuard{since: time.Now(), level: -1}
	var cursor logCursor
	var sends sync.WaitGroup
	defer sends.Wait()
	announce := func(now time.Time) {
		if n := v.announce(now, control.intent.Load(), track); n != nil {
			sends.Add(1)
			go func() { defer sends.Done(); g.announceLocal(ctx, *n) }()
		}
	}
	drain := func() {
		if s := control.shortcut.Swap(nil); s != nil && s.at.After(v.spot.at) {
			v.spot = *s
		}
		if !cursor.read(path, func(line []byte) {
			if stream, at, valid := readFollowerEvent(line); valid {
				heartbeat.Store(&followerPlayback{id: stream, updated: at})
			}
			old, changes := v.origin.request, v.changes
			now := time.Now()
			v.observe(line, now, track)
			if old != v.origin.request || changes != v.changes {
				control.generation.Add(1)
			}
			if old != v.origin.request {
				origin := v.origin
				control.routed.Store(&origin)
				announce(now)
			}
		}) {
			v = volumeGuard{since: time.Now(), level: -1}
			heartbeat.Store(nil)
			control.generation.Add(1)
		}
	}
	var refresh time.Time
	p.art.volumeControl.Store(control)
	defer p.art.volumeControl.Store(nil)
	for ctx.Err() == nil {
		drain()
		now := time.Now()
		announce(now)
		v.reconcile(ctx, now, &g.localVolume, mixer, track, drain)
		if level, changed := control.apply(ctx, time.Now(), drain); changed {
			v.level = level
		}
		if v.level < 0 && !now.Before(refresh) {
			refresh = now.Add(3 * time.Second)
			if level, ok := mixer.level(ctx); ok {
				v.level = level
			}
		}
		if !waitFor(ctx, 50*time.Millisecond) {
			return
		}
	}
}
