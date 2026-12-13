package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// Mini 2's directive snapshot wraps the current audio_play JSON at 1/2/6.
// Only the public cover identifier leaves the device. Never log the directive:
// the same envelope contains credentials for the audio stream.
func directiveBytes(data []byte, field uint64) []byte {
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 || tag == 0 {
			return nil
		}
		data = data[n:]
		switch tag & 7 {
		case 0:
			_, n = binary.Uvarint(data)
			if n <= 0 {
				return nil
			}
			data = data[n:]
		case 2:
			size, n := binary.Uvarint(data)
			if n <= 0 || size > uint64(len(data)-n) {
				return nil
			}
			data = data[n:]
			if tag>>3 == field {
				return data[:size]
			}
			data = data[size:]
		case 1:
			if len(data) < 8 {
				return nil
			}
			data = data[8:]
		case 5:
			if len(data) < 4 {
				return nil
			}
			data = data[4:]
		default:
			return nil
		}
	}
	return nil
}

var musicCoverPath = regexp.MustCompile(`^avatars\.yandex\.net/get-music-content/[0-9]+/[A-Za-z0-9._-]+/%%$`)

func coverAddress(path string) string {
	path = strings.TrimPrefix(path, "https://")
	if !musicCoverPath.MatchString(path) {
		return ""
	}
	return "https://" + strings.TrimSuffix(path, "%%") + "100x100"
}

// Only extract the public track ID and artwork. The rest of a directive can
// contain stream credentials; never retain or log the envelope.
type musicTrack struct {
	id, cover     string
	group, leader string
	offsetMS      int64
	followerID    string // native group stream; never a candidate for a solo handoff
	radio         string // local stream fingerprint; never used as a catalog ID
	state         string // active, radio, empty, paused, other or unknown
}

func sessionFingerprint(token string) string {
	if token == "" {
		return ""
	}
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

func (t musicTrack) quiet() bool { return t.state == "empty" || t.state == "paused" }

func parseMusicTrack(data []byte) musicTrack {
	if len(data) == 0 {
		return musicTrack{state: "empty"}
	}
	directive := directiveBytes(directiveBytes(data, 1), 2)
	payload := directiveBytes(directive, 6)
	if string(directiveBytes(directive, 1)) == "multiroom_slave_play" {
		return multiroomArtwork(payload)
	}
	var d struct {
		Screen string `json:"screen_type"`
		Token  string `json:"multiroom_token"`
		Paused *bool  `json:"set_pause"`
		Stream struct {
			ID       json.RawMessage `json:"id"`
			OffsetMS int64           `json:"offset_ms"`
		} `json:"stream"`
		Metadata struct {
			Art    string `json:"art_image_url"`
			Glagol struct {
				Music struct {
					ID    json.RawMessage `json:"id"`
					Cover string          `json:"cover_uri"`
				} `json:"music_metadata"`
			} `json:"glagol_metadata"`
		} `json:"metadata"`
	}
	if json.Unmarshal(payload, &d) != nil {
		return musicTrack{state: "unknown"}
	}
	// A named music request can be answered with a radio station. The
	// snapshot alone never authorizes a pause: require a matching radio
	// track_start from the same SDK request as well (see editionGate).
	if d.Token == "" && (d.Screen == "Radio" || d.Screen == "Music" && catalogID(d.Stream.ID) == "" && catalogID(d.Metadata.Glagol.Music.ID) == "") {
		var stream string
		if json.Unmarshal(d.Stream.ID, &stream) == nil && stream != "" && len(stream) <= 128 && d.Paused != nil {
			if *d.Paused {
				return musicTrack{state: "paused"}
			}
			return musicTrack{state: "radio", radio: sessionFingerprint(stream), offsetMS: d.Stream.OffsetMS}
		}
	}
	if d.Screen != "Music" {
		return musicTrack{state: "other"}
	}
	if d.Paused != nil && *d.Paused {
		return musicTrack{state: "paused"}
	}
	t := musicTrack{state: "active", group: sessionFingerprint(d.Token), offsetMS: d.Stream.OffsetMS}
	t.cover = coverAddress(d.Metadata.Art)
	if t.cover == "" {
		t.cover = coverAddress(d.Metadata.Glagol.Music.Cover)
	}
	if d.Paused != nil {
		t.id = catalogID(d.Metadata.Glagol.Music.ID)
		if t.id == "" {
			t.id = catalogID(d.Stream.ID)
		}
	}
	return t
}

// A follower receives the master's playback state, not a local audio_play.
// Its public cover drives the LEDs; it must not trigger a solo pause/aplay.
func multiroomArtwork(payload []byte) musicTrack {
	var d struct {
		State  string `json:"state"`
		Token  string `json:"multiroomToken"`
		Leader string `json:"netAudioClockHost"`
		Params struct {
			Player struct {
				State string `json:"state"`
				Audio struct {
					ID       json.RawMessage `json:"id"`
					Type     string          `json:"type"`
					Metadata struct {
						Art string `json:"artImageUrl"`
					} `json:"metadata"`
				} `json:"audio"`
			} `json:"audioParams"`
		} `json:"multiroomParams"`
	}
	if json.Unmarshal(payload, &d) != nil {
		return musicTrack{state: "unknown"}
	}
	player := d.Params.Player
	id := catalogID(player.Audio.ID)
	if id == "" || d.State != "PLAYING" || player.State != "PLAYING" || player.Audio.Type != "Track" {
		return musicTrack{state: "other"}
	}
	return musicTrack{state: "active", followerID: id, group: sessionFingerprint(d.Token), leader: d.Leader, cover: coverAddress(player.Audio.Metadata.Art)}
}

func nativeTrack() musicTrack {
	const path = "/tmp/directiveSequencerState.proto"
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 256<<10 {
		return musicTrack{state: "unknown"}
	}
	f, err := os.Open(path)
	if err != nil {
		return musicTrack{state: "unknown"}
	}
	defer f.Close()
	data, err := readAllLimited(f, 256<<10)
	if err != nil {
		return musicTrack{state: "unknown"}
	}
	return parseMusicTrack(data)
}

type nativeArtwork struct {
	library         atomic.Pointer[indexStore]
	speechIdleUntil atomic.Int64
	volumeControl   atomic.Pointer[volumeControl]
	radioControl    atomic.Pointer[radioControl]
	volumeAPI       luna                       // immutable, local Luna only
	rooms           *musicGroup                // immutable route configuration, set before starting the player
	promotionCover  atomic.Pointer[musicTrack] // same recording between solo teardown and group preparation
	renderingNative atomic.Bool
	nativeMusic     atomic.Bool                   // firmware music renderer selected for Station 2
	promoteAt       atomic.Int64                  // fresh firmware request to change the playback route
	stopAt          atomic.Int64                  // last explicit pause/stop (Unix nanoseconds)
	lastSpeech      atomic.Pointer[resumeRequest] // final intent only; no transcript retained
	volumeAt        atomic.Int64                  // final voice volume event, not a local transport command
	claimedResume   atomic.Int64                  // last request used at a bookmark handoff (speech or log)
	follower        followerPlayback              // accessed only by the artwork watcher
	color           atomic.Pointer[[3]float64]
	replacement     atomic.Pointer[musicTrack]
}

func (a *nativeArtwork) displayTrack() *musicTrack {
	if t := a.replacement.Load(); t != nil {
		return t
	}
	return a.promotionCover.Load()
}

func (a *nativeArtwork) coverURL() string {
	if t := a.displayTrack(); t != nil {
		return t.cover
	}
	paths, _ := filepath.Glob("/proc/asound/card*/pcm*p/sub*/status")
	for _, p := range paths {
		status, _ := os.ReadFile(p)
		if bytes.HasPrefix(status, []byte("state: RUNNING\n")) {
			track := nativeTrack()
			if track.followerID != "" && !a.follower.playing("/data/quasar/daemons_logs/maind.log", track.followerID, time.Now()) {
				return ""
			}
			return track.cover
		}
	}
	return ""
}

func readAllLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("image exceeds size limit")
	}
	return b, err
}

type coverBin struct {
	weight uint64 // sum of 16-bit pixel opacities
	sum    [3]uint64
}

func (b coverBin) mean() [3]float64 {
	var rgb [3]float64
	for i, sum := range b.sum {
		rgb[i] = float64(sum) / float64(b.weight*65535)
	}
	return rgb
}

// Keep a real accent on neutral sleeves without letting an isolated bright
// logo set the intensity of a nearly black photograph.
func artworkAccent(bins *[512]coverBin, dominant [3]float64, levels *[256]uint64, total uint64) [3]float64 {
	peak := max(dominant[0], dominant[1], dominant[2])
	low := min(dominant[0], dominant[1], dominant[2])
	if peak < .12 || low >= .85*peak {
		var accent, visible coverBin
		for _, b := range bins {
			if b.weight <= 65535 || b.weight*200 < total {
				continue
			}
			rgb := b.mean()
			v := max(rgb[0], rgb[1], rgb[2])
			if v < .12 {
				continue
			}
			if b.weight > visible.weight {
				visible = b
			}
			if min(rgb[0], rgb[1], rgb[2]) <= .75*v && b.weight > accent.weight {
				accent = b
			}
		}
		if accent.weight > 0 {
			dominant = accent.mean()
		} else if peak < .12 && visible.weight > 0 {
			dominant = visible.mean()
		}
	}
	peak = max(dominant[0], dominant[1], dominant[2])
	low = min(dominant[0], dominant[1], dominant[2])
	if low >= .92*peak {
		// Near-neutral JPEG noise is not a hue. Leave white balance to the output.
		grey := .2126*dominant[0] + .7152*dominant[1] + .0722*dominant[2]
		dominant = [3]float64{grey, grey, grey}
		peak = grey
	} else if low < .85*peak {
		for i, v := range dominant {
			dominant[i] = max(0, v-.30*(peak-v))
		}
	}
	// Let a subject reach twice the value of the 80th-percentile pixel. A small
	// accent on black can still reach 20%; nothing is ever raised to this cap.
	var weight uint64
	for v, count := range levels {
		weight += count
		if weight*5 < total*4 {
			continue
		}
		limit := max(.20, 2*float64(v)/255)
		if peak > limit {
			for i := range dominant {
				dominant[i] *= limit / peak
			}
		}
		break
	}
	return dominant
}

// Pick the most populated colour neighbourhood rather than averaging
// complementary colours into grey. Sample at most a 64x64 grid.
func coverColor(r io.Reader, useAccents bool) ([3]float64, bool) {
	var zero [3]float64
	b, err := readAllLimited(r, 1<<20)
	if err != nil {
		return zero, false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 1024*1024/cfg.Height {
		return zero, false
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return zero, false
	}
	var bins [512]coverBin
	var levels [256]uint64
	var total uint64
	best := 0
	bounds := img.Bounds()
	for y := bounds.Min.Y; y < bounds.Max.Y; y += max(1, (cfg.Height+63)/64) {
		for x := bounds.Min.X; x < bounds.Max.X; x += max(1, (cfg.Width+63)/64) {
			r, g, b, a := img.At(x, y).RGBA()
			if a == 0 {
				continue
			}
			weight := uint64(65535)
			if useAccents {
				// RGBA returns premultiplied components. A translucent red is still
				// red, but must cast a smaller vote than an opaque background pixel.
				r, g, b = r*65535/a, g*65535/a, b*65535/a
				weight = uint64(a)
				levels[max(r, g, b)>>8] += weight
				total += weight
			}
			i := (r>>13)<<6 | (g>>13)<<3 | b>>13
			slot := &bins[i]
			slot.weight += weight
			for j, v := range [3]uint32{r, g, b} {
				slot.sum[j] += uint64(v) * weight
			}
			if slot.weight > bins[best].weight {
				best = int(i)
			}
		}
	}
	if bins[best].weight == 0 {
		return zero, false
	}
	rgb := bins[best].mean()
	if useAccents {
		rgb = artworkAccent(&bins, rgb, &levels, total)
	}
	return rgb, true
}

func (a *nativeArtwork) watch(ctx context.Context, useAccents bool) {
	client := &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var cached, attempt string
	var lookupID, lookupCover string
	var lookupRetry time.Time
	var color *[3]float64
	var retry time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			url := a.coverURL()
			if t := a.displayTrack(); t != nil && url == "" && numericID.MatchString(t.id) {
				if lookupID != t.id || (lookupCover == "" && !now.Before(lookupRetry)) {
					lookupID = t.id
					lookupRetry = now.Add(15 * time.Second)
					lookupCover = trackCover(ctx, client, t.id)
				}
				url = lookupCover
			}
			if url != "" && url == cached {
				a.color.Store(color)
				continue
			}
			a.color.Store(nil)
			if url == "" || (url == attempt && now.Before(retry)) {
				continue
			}
			attempt = url
			retry = now.Add(15 * time.Second)
			req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
			if err != nil {
				continue
			}
			resp, err := client.Do(req)
			if err != nil {
				continue
			}
			if resp.StatusCode != 200 {
				resp.Body.Close()
				continue
			}
			rgb, ok := coverColor(resp.Body, useAccents)
			resp.Body.Close()
			if !ok {
				continue
			}
			color = &rgb
			cached = url
			if t := a.displayTrack(); a.coverURL() == url || (t != nil && lookupCover == url && lookupID == t.id) {
				a.color.Store(color)
			}
		}
	}
}

func trackCover(ctx context.Context, client *http.Client, id string) string {
	if !numericID.MatchString(id) {
		return ""
	}
	r, err := publicGet(ctx, client, "https://api.music.yandex.net/tracks/"+id)
	if err != nil {
		return ""
	}
	defer r.Body.Close()
	var reply struct {
		Result []struct {
			Cover string          `json:"coverUri"`
			ID    json.RawMessage `json:"id"`
		} `json:"result"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&reply) != nil {
		return ""
	}
	for _, track := range reply.Result {
		if catalogID(track.ID) == id {
			return coverAddress(track.Cover)
		}
	}
	return ""
}
