package main

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ryysel/Station-Music-Light/internal/lightwire"
)

type colorMusicConfig struct {
	Enabled    *bool    `json:"enabled"`
	Background string   `json:"background"`
	Colors     []string `json:"colors"`
	Spots      int      `json:"spots"`
	Brightness float64  `json:"brightness"`
	Speed      float64  `json:"speed"`
}

type colorMusicVisualizer struct {
	bands    [8]float64
	peaks    [8]float64
	energy   float64
	drum     float64
	t        float64
	colorPos float64
	last     time.Time
	offset   [8]float64
	speed    [8]float64
	phase    [8]float64
	rng      *rand.Rand
	palette  [][3]float64
	cfg      colorMusicConfig
	cfgAt    time.Time
	cfgPath  string
}

func defaultColorMusicConfig() colorMusicConfig {
	on := false
	defaults := lightwire.Defaults()
	return colorMusicConfig{Enabled: &on, Background: defaults.Background, Colors: defaults.Colors, Spots: defaults.Spots,
		Brightness: float64(defaults.Brightness) / 100, Speed: float64(defaults.Speed) / 100}
}

func newColorMusicVisualizer() *colorMusicVisualizer {
	v := newLava(defaultColorMusicConfig())
	state := os.Getenv("LUNA_PLUGIN_STATE")
	if state == "" {
		state = "/data/yam/var/luna/data/plugins/plugin-state/airplay.music-light"
	}
	v.cfgPath = filepath.Join(state, "colormusic.json")
	v.refreshConfig()
	return v
}

func newLava(cfg colorMusicConfig) *colorMusicVisualizer {
	v := &colorMusicVisualizer{}
	v.rng = rand.New(rand.NewSource(time.Now().UnixNano()))
	for i := range v.offset {
		v.offset[i] = v.rng.Float64()
		v.speed[i] = 0.65 + v.rng.Float64()*0.7
		v.phase[i] = v.rng.Float64() * 2 * math.Pi
	}
	v.colorPos = v.rng.Float64()
	v.setConfig(cfg)
	return v
}

func (v *colorMusicVisualizer) refreshConfig() {
	now := time.Now()
	if !v.cfgAt.IsZero() && now.Sub(v.cfgAt) < 2*time.Second {
		return
	}
	v.cfgAt = now
	data, err := os.ReadFile(v.cfgPath)
	if os.IsNotExist(err) {
		v.setConfig(defaultColorMusicConfig())
		return
	}
	if err != nil || len(data) > 16384 {
		return
	}
	cfg := defaultColorMusicConfig()
	if err := json.Unmarshal(data, &cfg); err != nil {
		return
	}
	v.setConfig(cfg)
}

func (v *colorMusicVisualizer) enabled() bool {
	v.refreshConfig()
	return v.cfg.Enabled != nil && *v.cfg.Enabled
}

func (v *colorMusicVisualizer) setConfig(cfg colorMusicConfig) {
	v.cfg = cfg
	v.palette = v.palette[:0]
	for _, raw := range cfg.Colors {
		if c, ok := parseColor(raw); ok {
			v.palette = append(v.palette, c)
		}
		if len(v.palette) == 32 {
			break
		}
	}
	if len(v.palette) == 0 {
		for _, raw := range defaultColorMusicConfig().Colors {
			c, _ := parseColor(raw)
			v.palette = append(v.palette, c)
		}
	}
}

func parseColor(value string) ([3]float64, bool) {
	var r, g, b int
	value = strings.TrimSpace(value)
	if len(value) != 7 || value[0] != '#' {
		return [3]float64{}, false
	}
	if _, err := fmt.Sscanf(value[1:], "%02x%02x%02x", &r, &g, &b); err != nil {
		return [3]float64{}, false
	}
	return [3]float64{float64(r) / 255, float64(g) / 255, float64(b) / 255}, true
}

func paletteColor(colors [][3]float64, pos float64) [3]float64 {
	if len(colors) == 1 {
		return colors[0]
	}
	pos -= math.Floor(pos)
	x := pos * float64(len(colors))
	i0 := int(math.Floor(x)) % len(colors)
	i1 := (i0 + 1) % len(colors)
	f := x - math.Floor(x)
	f = f * f * (3 - 2*f)
	a, b := colors[i0], colors[i1]
	return [3]float64{a[0] + (b[0]-a[0])*f, a[1] + (b[1]-a[1])*f, a[2] + (b[2]-a[2])*f}
}

func max3(a, b, c float64) float64 { return math.Max(a, math.Max(b, c)) }

func colorByte(v float64) int {
	if v < 0 || math.IsNaN(v) {
		return 0
	}
	if v > 1 {
		return 255
	}
	return int(math.Round(v * 255))
}

// frame renders the native "lava_beat"-like style: a dark background with a
// few soft glowing spots. Station 2 uses its real 2D LED layout (station2_map.go)
// and Manhattan-distance blobs, like the native polar/lava presets. Other
// models fall back to a 1D version along their ring. Spot colours walk
// continuously through the configured palette.
func (v *colorMusicVisualizer) frame(s *spectrum, o output) []string {
	if !v.enabled() {
		return nil
	}
	return v.render(s.bands, o)
}

// The panel and the opt-in AirPlay effect have independent configurations.
func (v *colorMusicVisualizer) render(bands [8]float64, o output) []string {
	count := o.count
	if count <= 0 {
		return nil
	}
	out := make([]string, count)
	now := time.Now()
	dt := 0.05
	if !v.last.IsZero() {
		if d := now.Sub(v.last).Seconds(); d > 0 && d < 0.5 {
			dt = d
		}
	} else {
		v.last = now
	}
	v.last = now
	v.t += dt

	attack := 1 - math.Exp(-dt/0.09)
	release := 1 - math.Exp(-dt/0.45)
	for i := range v.bands {
		a := release
		if bands[i] > v.bands[i] {
			a = attack
		}
		v.bands[i] += (bands[i] - v.bands[i]) * a
		v.peaks[i] = math.Max(v.bands[i], v.peaks[i]*math.Exp(-dt/0.50))
	}
	low := max3(v.bands[0], 0.88*v.bands[1], 0.68*v.bands[2])
	mid := 0.45*v.bands[3] + 0.35*v.bands[4] + 0.20*v.bands[5]
	high := math.Max(v.bands[6], 0.85*v.bands[7])
	peakLow := max3(v.peaks[0], 0.88*v.peaks[1], 0.68*v.peaks[2])
	peakMid := 0.45*v.peaks[3] + 0.35*v.peaks[4] + 0.20*v.peaks[5]
	peakHigh := math.Max(v.peaks[6], 0.85*v.peaks[7])
	targetEnergy := (low + mid + high) / 3
	v.energy += (targetEnergy - v.energy) * (1 - math.Exp(-dt/0.12))
	drumTarget := math.Max(peakLow, math.Max(peakMid, peakHigh))
	if drumTarget > v.drum {
		v.drum += (drumTarget - v.drum) * (1 - math.Exp(-dt/0.055))
	} else {
		v.drum += (drumTarget - v.drum) * (1 - math.Exp(-dt/0.24))
	}

	groupAmp := func(base, peak float64) float64 {
		val := base + 0.45*(peak-base)
		if val < 0 {
			val = 0
		}
		if val > 1 {
			val = 1
		}
		return 0.08 + 0.92*math.Pow(val, 1.10)
	}
	amps := [3]float64{groupAmp(low, peakLow), groupAmp(mid, peakMid), groupAmp(high, peakHigh)}

	bg, ok := parseColor(v.cfg.Background)
	if !ok {
		bg = [3]float64{0, 1.0 / 255, 30.0 / 255}
	}
	colors := v.palette
	spots := v.cfg.Spots
	if spots < 1 {
		spots = 1
	}
	if spots > 8 {
		spots = 8
	}
	speed := v.cfg.Speed
	if speed <= 0 {
		speed = 1
	}
	if speed > 4 {
		speed = 4
	}
	brightScale := v.cfg.Brightness
	if brightScale <= 0 {
		brightScale = 0.85
	}
	if brightScale > 1.5 {
		brightScale = 1.5
	}
	colorSpeed := speed
	v.colorPos += dt * (0.016 + 0.020*v.energy) * colorSpeed
	v.colorPos -= math.Floor(v.colorPos)

	accum := make([][3]float64, count)
	bgGain := 0.86 + 0.14*math.Min(1, v.energy*1.4)
	for i := 0; i < count; i++ {
		accum[i][0] = bg[0] * bgGain
		accum[i][1] = bg[1] * bgGain
		accum[i][2] = bg[2] * bgGain
	}

	if o.model == "yandexstation_2" && count == len(station2LEDPositions) {
		for j := 0; j < spots; j++ {
			grp := j % 3
			amp := amps[grp]
			// Spot 0 is the livelier percussion/drum spot: it follows the
			// sharpest peak across bands and pulses a bit stronger and faster.
			if j == 0 {
				amp = 0.08 + 0.92*math.Pow(math.Min(1, v.drum), 1.0)
			}
			// Size follows the slow global energy, with a gentle per-spot pulse.
			radius := 0.15 + 0.09*math.Min(1, v.energy*1.2) + 0.025*amp
			if j == 0 {
				radius += 0.035 * amp
			}
			angX := v.t*0.17*speed*v.speed[j%8] + v.phase[j%8]
			angY := v.t*0.13*speed*v.speed[(j+3)%8] + v.phase[(j+5)%8]
			cx := 0.50 + 0.34*math.Sin(angX)
			cy := 0.50 + 0.34*math.Cos(angY)
			col := paletteColor(colors, v.colorPos+float64(j)*0.29+float64(grp)*0.11)
			for i := 0; i < count && i < len(station2LEDPositions); i++ {
				if i == 88 {
					continue
				}
				p := station2LEDPositions[i]
				d := math.Abs(p.x-cx) + math.Abs(p.y-cy)
				if d >= radius {
					continue
				}
				w := 1 - d/radius
				w = w * w * (3 - 2*w)
				w *= amp
				accum[i][0] += col[0] * w
				accum[i][1] += col[1] * w
				accum[i][2] += col[2] * w
			}
		}
	} else {
		// 1D fallback for ring/logo models.
		span := float64(count)
		for j := 0; j < spots; j++ {
			grp := j % 3
			amp := amps[grp]
			if j == 0 {
				amp = 0.08 + 0.92*math.Pow(math.Min(1, v.drum), 1.0)
			}
			sigma := 0.055 + 0.045*amp
			center := math.Mod(v.offset[j%8]+v.t*0.055*speed*v.speed[j%8], 1.0)
			center += 0.05 * math.Sin(v.t*0.25*speed+v.phase[j%8])
			center = math.Mod(center+1, 1)
			col := paletteColor(colors, v.colorPos+float64(j)*0.29+float64(grp)*0.11)
			for _, cpos := range []float64{center, center + 1, center - 1} {
				lo := int(math.Floor((cpos-4*sigma)*span)) - 1
				hi := int(math.Ceil((cpos+4*sigma)*span)) + 1
				if lo < 0 {
					lo = 0
				}
				if hi >= count {
					hi = count - 1
				}
				for i := lo; i <= hi; i++ {
					p := float64(i) / span
					d := p - cpos
					w := math.Exp(-(d * d) / (2 * sigma * sigma))
					if w < 0.002 {
						continue
					}
					w *= amp
					accum[i][0] += col[0] * w
					accum[i][1] += col[1] * w
					accum[i][2] += col[2] * w
				}
			}
		}
	}

	for i := 0; i < count; i++ {
		r := accum[i][0] * brightScale
		g := accum[i][1] * brightScale
		b := accum[i][2] * brightScale
		out[i] = fmt.Sprintf("#%02x%02x%02x", colorByte(r), colorByte(g), colorByte(b))
	}
	return out
}
