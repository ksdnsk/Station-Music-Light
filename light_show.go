package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"github.com/ryysel/Station-Music-Light/internal/lightwire"
)

type lightMixer interface {
	stockPlayerAlone() bool
	sample(*spectrum, *float64) bool
}

// All rendering state belongs to the display goroutine. Playback never
// waits for the panel and changing effects never restarts the player.
type lightShow struct {
	out            output
	art            *nativeArtwork
	mix            lightMixer
	lock           string
	palette        *stationPalette
	receiver       *colorMusicVisualizer
	applied        *lightSnapshot
	lava           *colorMusicVisualizer
	eq             [8]float64
	audio          spectrum
	envelope       float64
	owned          bool
	lit            *musicTrack
	firmware       bool
	follower       followerPlayback
	nextTrackCheck time.Time
	stockTrack     bool
}

func (d *lightShow) idle() bool {
	return d.art.speechIdleUntil.Load() > time.Now().UnixNano()
}

func (d *lightShow) release(ctx context.Context) {
	if !d.owned {
		return
	}
	// A late ring Off can erase the next owner's first frame. Station 2
	// compares the last panel frame before clearing any pixels.
	if d.out.fb == nil && (!d.idle() || airplayPlaying(d.lock)) {
		d.owned = false
	} else if d.out.off(ctx) == nil {
		d.owned = false
	}
}

func (d *lightShow) resetAudio() {
	d.audio.bands = [8]float64{}
	d.audio.peaks = [8]float64{}
	d.audio.history = [4]float64{}
	d.eq = [8]float64{}
	d.envelope = 0
	d.lava = nil
	d.firmware = false
}

// An effect can run before artwork downloads, or on a track without a
// cover. Still require an active music directive and the sole stock mixer
// owner; arbitrary speaker PCM (including notifications) is insufficient.
func (d *lightShow) musicActive() bool {
	now := time.Now()
	if !now.Before(d.nextTrackCheck) {
		t := nativeTrack()
		d.stockTrack = t.state == "active" && (t.followerID == "" || d.follower.playing("/data/quasar/daemons_logs/maind.log", t.followerID, now))
		d.nextTrackCheck = now.Add(250 * time.Millisecond)
	}
	return d.stockTrack
}

func (d *lightShow) clearPalette(ctx context.Context) {
	if d.palette != nil {
		_ = d.palette.update(ctx, nil)
	}
}

func scaleColor(rgb [3]float64, percent int) [3]float64 {
	for i := range rgb {
		rgb[i] *= float64(percent) / 100
	}
	return rgb
}

func (d *lightShow) tick(ctx context.Context, s *lightSnapshot) string {
	cfg := s.settings
	if d.applied != s {
		if d.out.fb != nil && d.applied != nil && d.applied.settings.Mode != cfg.Mode {
			d.release(ctx)
		}
		d.nextTrackCheck = time.Time{}
		d.applied = s
		d.resetAudio()
	}
	playing, external := airplayDisplay(d.lock)
	delegate := playing && external && d.out.fb != nil && cfg.Mode != "off" && d.receiver.enabled()
	if playing || cfg.Mode == "off" {
		d.clearPalette(ctx)
		d.lit = nil
		d.nextTrackCheck = time.Time{}
		if !delegate {
			d.release(ctx)
			d.resetAudio()
			if playing {
				return "airplay"
			}
			return "off"
		}
	}
	track := d.art.displayTrack()
	if track == nil {
		d.lit = nil
	}
	rgb := d.art.color.Load()
	effect := cfg.Mode == "eq" || cfg.Mode == "lava"
	// Keep an active replacement's native music layer during speech.
	// Quasar overlays the assistant itself. Direct writes always require idle.
	nativeReplacement := d.art.renderingNative.Load() || d.art.promotionCover.Load() != nil
	stock := false
	if !playing && track == nil && d.idle() {
		if effect {
			stock = d.musicActive()
		} else {
			stock = rgb != nil
		}
		stock = stock && d.mix.stockPlayerAlone()
	}
	if !playing && d.palette != nil && !effect {
		var color *[3]float64
		if nativeReplacement || stock {
			color = rgb
			if color != nil && cfg.Mode == "cover" {
				dimmed := scaleColor(*color, cfg.Brightness)
				color = &dimmed
			}
		}
		_ = d.palette.update(ctx, color)
		if color != nil && d.palette.active {
			if track != nil && d.idle() && !airplayPlaying(d.lock) {
				gain := .35
				if cfg.Mode == "cover" {
					gain = max(color[0], color[1], color[2])
				}
				if hold, err := d.out.fb.fillMusicGapAt(*color, gain); err == nil {
					d.owned = hold
				}
			} else {
				d.release(ctx)
			}
			if !d.idle() {
				return "speech"
			}
			return "native"
		}
	}
	if !d.idle() {
		d.release(ctx)
		if !nativeReplacement {
			d.clearPalette(ctx)
		}
		return "speech"
	}
	if !delegate && track == nil && !stock {
		d.clearPalette(ctx)
		d.release(ctx)
		d.resetAudio()
		return "idle"
	}
	animated := (delegate || cfg.Mode != "cover") && d.mix.sample(&d.audio, &d.envelope)
	if (delegate || effect) && !animated {
		d.clearPalette(ctx)
		d.release(ctx)
		d.resetAudio()
		return "no_pcm"
	}
	if rgb == nil {
		rgb = &[3]float64{}
		if d.out.usesArtworkAccents() {
			rgb = &[3]float64{.07, .07, .07}
		}
	}
	var colors []string
	switch {
	case delegate:
		colors = d.receiver.render(d.audio.bands, d.out)
	case effect:
		if !d.firmware || (!stock && !nativeReplacement) {
			d.clearPalette(ctx)
		}
		colors = d.effectFrame(cfg)
	case cfg.Mode == "cover":
		colors = d.out.coverFrame(*rgb, cfg.Brightness)
	default:
		colors = d.out.frame(*rgb, &d.audio, animated)
	}
	return d.draw(ctx, cfg, track, colors, delegate, animated, stock || nativeReplacement)
}

func (d *lightShow) draw(ctx context.Context, cfg lightwire.Settings, track *musicTrack, colors []string, delegate, animated, native bool) string {
	effect := cfg.Mode == "eq" || cfg.Mode == "lava"
	// Audio reads and the native helper can take longer than one tick.
	// Re-check ownership immediately before touching either display.
	if !d.idle() {
		d.release(ctx)
		if !d.art.renderingNative.Load() {
			d.clearPalette(ctx)
		}
		return "speech"
	}
	if active, handed := airplayDisplay(d.lock); active != delegate || (active && !handed) {
		d.clearPalette(ctx)
		d.release(ctx)
		return "airplay"
	}
	if err := d.out.draw(ctx, colors); err != nil {
		if errors.Is(err, errFramebufferBusy) {
			d.owned = false
			if effect && !delegate && d.palette != nil && native {
				// Never compete with a running firmware animation. Give its
				// music layer a stable hue; frequent changes restart Quasar.
				d.firmware = true
				color := scaleColor(d.lava.palette[0], cfg.Brightness)
				_ = d.palette.update(ctx, &color)
				if d.palette.active {
					return "native_color"
				}
			}
			return "firmware"
		}
		return "error"
	}
	d.owned = true
	if d.firmware {
		d.clearPalette(ctx)
		d.firmware = false
	}
	if delegate {
		return "delegated"
	}
	if track != nil && track != d.lit && d.art.color.Load() != nil {
		d.lit = track
		label := cfg.Mode
		if label == "auto" || label == "cover" {
			label = "cover colors"
		}
		fmt.Fprintf(os.Stderr, "Music Light: track %s: %s sent to %d LEDs (animated=%t)\n", track.id, label, d.out.count, animated)
	}
	return cfg.Mode
}

func (d *lightShow) effectFrame(cfg lightwire.Settings) []string {
	if d.lava == nil {
		d.lava = newLava(colorMusicConfig{Colors: cfg.Colors, Background: cfg.Background, Spots: cfg.Spots,
			Speed: float64(cfg.Speed) / 100, Brightness: float64(cfg.Brightness) / 100})
	}
	bands := d.audio.bands
	for i := 0; i < 2; i++ {
		bands[i] = min(1, bands[i]*float64(cfg.Bass)/100)
	}
	if cfg.Mode == "lava" {
		return d.lava.render(bands, d.out)
	}

	// Eight columns on Station 2; contiguous frequency sectors on a ring.
	// Merge adjacent bands for small rings and a single RGB logo.
	for i, b := range bands {
		tau := .18
		if b > d.eq[i] {
			tau = .04
		}
		d.eq[i] += (b - d.eq[i]) * (1 - math.Exp(-.05*d.lava.cfg.Speed/tau))
	}
	colors := make([]string, d.out.count)
	n := min(len(d.eq), len(colors))
	for i := range colors {
		column := i * n / len(colors)
		height := 0.
		if d.out.model == "yandexstation_2" && len(colors) == station2LEDs {
			point := station2LEDPositions[i]
			column = min(n-1, int(point.x*float64(n)))
			height = 1 - point.y
		}
		level := 0.
		dominant := column
		for j := column * len(d.eq) / n; j < (column+1)*len(d.eq)/n; j++ {
			if d.eq[j] > level {
				level = d.eq[j]
				dominant = j
			}
		}
		if height > 0 {
			level = min(1, max(0, (level-height)*12+.5))
		}
		pos := float64(column) / float64(max(1, n-1))
		if n < 8 {
			pos = float64(dominant) / 7
		}
		palette := d.lava.palette
		color := paletteColor(palette, pos*float64(len(palette)-1)/float64(len(palette)))
		colors[i] = lightHex(color, level*d.lava.cfg.Brightness)
	}
	return colors
}

func lightHex(rgb [3]float64, gain float64) string {
	return fmt.Sprintf("#%02x%02x%02x", colorByte(rgb[0]*gain), colorByte(rgb[1]*gain), colorByte(rgb[2]*gain))
}
