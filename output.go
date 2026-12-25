package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type output struct {
	model string
	l     luna
	path  string
	count int
	fb    *framebufferLED
}

func deviceOutput(ctx context.Context, l luna) (output, error) {
	var d struct {
		Model    string
		Features []string
	}
	// Luna autostarts services before the local HTTP listener is always ready.
	// The audio worker is already running independently of this discovery.
	for {
		if err := l.request(ctx, "GET", "/device", nil, &d); err == nil {
			break
		}
		if !waitFor(ctx, time.Second) {
			return output{}, ctx.Err()
		}
	}
	switch d.Model {
	case "orion", "pickle", "saturn", "yandexstation", "jbl_link_music":
		return output{model: d.Model}, fmt.Errorf("audio-only model %s", d.Model)
	}
	if d.Model == "yandexstation_2" {
		fb, err := openStation2LED()
		return output{model: d.Model, l: l, count: station2LEDs, fb: fb}, err
	}
	for _, zone := range []string{"ring", "logo"} {
		prefix := "led." + zone + "."
		rgb, count := false, 0
		for _, f := range d.Features {
			if f == prefix+"rgb" {
				rgb = true
			}
			if suffix, ok := strings.CutPrefix(f, prefix); ok {
				if n, err := strconv.Atoi(suffix); err == nil && n > 0 && n <= 256 {
					count = n
				}
			}
		}
		if rgb && count > 0 {
			return output{model: d.Model, l: l, path: "/led/" + zone, count: count}, nil
		}
	}
	return output{model: d.Model}, fmt.Errorf("no supported RGB ring or logo")
}

// Other profiles retain their original dominant-colour and brightness policy.
func (o output) usesArtworkAccents() bool {
	return o.model == "yandexmini_2" || o.model == "yandexplum" || o.model == "plum" || o.model == "yandexstation_2"
}

func (o output) draw(ctx context.Context, colors []string) error {
	if o.fb != nil {
		return o.fb.Colors(ctx, colors)
	}
	return o.l.post(ctx, o.path, map[string]any{"colors": colors}, nil)
}
func (o output) off(ctx context.Context) error {
	if o.fb != nil {
		return o.fb.Release(ctx)
	}
	return o.l.post(ctx, "/led/off/"+strings.TrimPrefix(o.path, "/led/"), struct{}{}, nil)
}
