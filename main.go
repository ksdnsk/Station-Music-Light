package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type luna struct {
	url, token string
	client     *http.Client
}

func (l luna) post(ctx context.Context, path string, body any, out any) error {
	return l.request(ctx, "POST", path, body, out)
}
func (l luna) request(ctx context.Context, method, path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	var payload io.Reader
	if body != nil {
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, l.url+path, payload)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Luna-Token", l.token)
	resp, err := l.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("Luna HTTP %d", resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(out)
	}
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}

func observeSpeech(ctx context.Context, l luna, idleUntil *atomic.Int64, interrupts *atomic.Uint64, art *nativeArtwork) {
	var lastTitleRequest string
	for ctx.Err() == nil {
		var e struct {
			Phase      string `json:"phase"`
			Source     string `json:"source"`
			RequestID  string `json:"request_id"`
			Final      bool   `json:"final"`
			Initial    bool   `json:"initial_snapshot"`
			Transcript string `json:"transcript"`
		}
		err := l.post(ctx, "/speech/next", struct{}{}, &e)
		if err == nil && !e.Initial && e.Final {
			intent := playbackIntent(e.Transcript)
			local := e.Source == "command"
			if intent == "volume" {
				now := time.Now()
				if !local {
					art.volumeAt.Store(now.UnixNano())
				}
				if c := art.volumeControl.Load(); c != nil {
					c.heard(ctx, l, now, e.Source, e.Phase, e.RequestID, e.Transcript)
				}
			} else if e.Transcript != "" {
				at := time.Now()
				play := intent == "play" || intent == "play-everywhere"
				if intent == "stop" {
					art.stopAt.Store(at.UnixNano())
				}
				// A new title supersedes the last play even when the song ID is unchanged.
				req := &resumeRequest{at: at, play: play, everywhere: intent == "play-everywhere", spotter: local}
				if intent == "" && !local {
					digest := sessionFingerprint(strings.ToLower(e.RequestID))
					// A final transcript can recur on a state change. Older
					// firmware may omit the ID: never start an idle song then;
					// an active edition still requires both matching SDK routes.
					if digest == "" || digest != lastTitleRequest {
						lastTitleRequest = digest
						if store := art.library.Load(); store != nil {
							if names := store.names.Load(); names != nil {
								req.edition = names.preferred(e.Transcript, digest)
								if digest != "" && art.replacement.Load() == nil {
									req.song = names.match(e.Transcript)
								}
							}
						}
						art.lastSpeech.Store(req)
					}
				} else {
					art.lastSpeech.Store(req)
				}
			}
			if intent != "" && art.replacement.Load() != nil {
				log.Printf("Full Music: replacement control: action=%s local=%t", intent, local)
			}
			// Play, previous and restart belong to the native queue. A new native
			// selection makes the replacement yield without sending a second command.
			// A spotter hit alone does not mean the firmware will start the next
			// song. Keep playing until a voice request or a new native directive.
			if intent == "next" && !local {
				radio := art.radioControl.Load()
				if radio == nil || !radio.claim(ctx, l, e.Phase, e.RequestID, e.Transcript) {
					interrupts.Add(1)
				}
			} else if intent == "stop" {
				interrupts.Add(1)
			}
		}
		if err == nil && e.Phase == "idle" {
			idleUntil.Store(time.Now().Add(2 * time.Second).UnixNano())
		} else {
			idleUntil.Store(0)
		}
		// Do not queue recognizer partials ahead of a cancellable final phrase.
		if err == nil && e.Phase != "" && e.Phase != "idle" && e.Phase != "unknown" {
			continue
		}
		delay := 100 * time.Millisecond
		if err != nil {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
func (o output) frame(rgb [3]float64, s *spectrum, animated bool) []string {
	if !o.usesArtworkAccents() {
		if rgb == [3]float64{} {
			rgb = [3]float64{.22, .22, .27}
		}
		if peak := max(rgb[0], rgb[1], rgb[2]); peak > 0 && peak < .60 {
			for i := range rgb {
				rgb[i] *= .60 / peak
			}
		}
	} else if o.model == "plum" || o.model == "yandexplum" {
		// Measured Lite 2 white balance. Scale all channels together at the
		// top end so bright pulses do not clip red and change the hue.
		rgb = [3]float64{rgb[0] * 1.5, rgb[1] * .5, rgb[2] * .71}
		peak := max(1, rgb[0], rgb[1], rgb[2])
		for i := range rgb {
			rgb[i] /= peak
		}
	}
	count := o.count
	levels := [3]float64{s.history[0], math.Max(s.history[1], s.history[2]), s.history[3]}
	out := make([]string, count)
	for i := range out {
		brightness := .75
		if animated {
			brightness = .09 + .9*math.Pow(levels[i*3/count], 1.3)
		}
		r := int(min(255, rgb[0]*255*brightness))
		g := int(min(255, rgb[1]*255*brightness))
		b := int(min(255, rgb[2]*255*brightness))
		out[i] = fmt.Sprintf("#%02x%02x%02x", r, g, b)
	}
	return out
}

// Discovery must not block speech or the display, even on an audio-only
// profile. The single discovery worker becomes the playback worker on success.
func runMedia(ctx context.Context, art *nativeArtwork, interrupts *atomic.Uint64, ready chan<- mediaCapabilities) {
	if mediaTool() == "" {
		log.Print("Full Music: light only (no Luna media interface)")
		return
	}
	for delay := time.Second; ctx.Err() == nil; delay = min(30*time.Second, 2*delay) {
		caps := getMediaCapabilities(ctx)
		if caps.API == 1 {
			ready <- caps
			if caps.Decode && caps.Output && fullMusicEnabled() {
				runFullMusic(ctx, art, interrupts, caps.PCM)
			} else {
				log.Print("Full Music: light only (replacement disabled or unsupported)")
			}
			return
		}
		if ctx.Err() == nil {
			log.Printf("Full Music: light only; retrying media discovery in %v", delay)
		}
		if !waitFor(ctx, delay) {
			return
		}
	}
}

func run(ctx context.Context, l luna) {
	art := nativeArtwork{volumeAPI: l}
	var workers sync.WaitGroup
	defer workers.Wait()

	idleUntil := &art.speechIdleUntil
	var interrupts atomic.Uint64
	workers.Add(1)
	go func() { defer workers.Done(); observeSpeech(ctx, l, idleUntil, &interrupts, &art) }()
	ready := make(chan mediaCapabilities, 1)
	workers.Add(1)
	go func() { defer workers.Done(); runMedia(ctx, &art, &interrupts, ready) }()
	lights, err := deviceOutput(ctx, l)
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "Music Light:", err)
		}
		<-ctx.Done()
		return
	}
	if lights.fb != nil {
		defer lights.fb.Close()
	}
	var palette *stationPalette
	var mix playbackMix
	if conf, err := os.ReadFile("/etc/asound.conf"); err == nil {
		mix, _ = parsePlaybackMix(string(conf))
	}
	workers.Add(1)
	go func() { defer workers.Done(); art.watch(ctx, lights.usesArtworkAccents()) }()
	var spectrum spectrum
	var envelope float64
	colorMusic := newColorMusicVisualizer()
	owned := false
	var lit *musicTrack
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	defer func() {
		if owned && (lights.fb != nil || time.Now().UnixNano() < idleUntil.Load()) {
			_ = lights.off(context.Background())
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case caps := <-ready:
			if lights.fb != nil {
				art.nativeMusic.Store(caps.Native)
				if caps.Palette {
					palette = &stationPalette{}
					defer palette.close()
				}
			}
		case <-tick.C:
			playing, external := airplayDisplay(airplayLockPath)
			airplayLightShow := playing && external && lights.fb != nil && colorMusic.enabled()
			if playing && !airplayLightShow {
				// The receiver now owns the lights. Never send a late Off to its ring.
				if owned && lights.fb != nil {
					_ = lights.off(ctx)
				}
				owned = false
				lit = nil
				continue
			}
			replacement := art.displayTrack()
			if replacement == nil {
				lit = nil
			}
			rgb := art.color.Load()
			if palette != nil && !airplayLightShow {
				// During native music let Quasar render the cover hue itself.
				// It can immediately overlay listening, calls or notifications.
				speechIdle := idleUntil.Load() > time.Now().UnixNano()
				// A native preset only configures the music layer. A speech overlay
				// (or a gap between speech events) must not reset that preset to
				// random while this recording is still playing. Direct framebuffer
				// writes below remain gated on a current idle speech observation.
				playingReplacement := art.renderingNative.Load() || art.promotionCover.Load() != nil
				var nativeColor *[3]float64
				if playingReplacement || (replacement == nil && speechIdle && rgb != nil && mix.pcm != "" && mix.stockPlayerAlone()) {
					nativeColor = rgb
				}
				_ = palette.update(ctx, nativeColor)
				if nativeColor != nil && palette.active {
					if replacement != nil && speechIdle {
						// The native renderer may acknowledge the palette before drawing its
						// first lit group frame. Fill only a blank main panel and leave the
						// firmware's logo and any active animation alone.
						if hold, err := lights.fb.fillMusicGap(*nativeColor); err == nil {
							owned = hold
						}
					} else if owned && lights.off(ctx) == nil {
						owned = false
					}
					continue
				}
			}
			if idleUntil.Load() <= time.Now().UnixNano() {
				if lights.fb != nil && owned && lights.off(ctx) != nil {
					continue
				}
				owned = false
				continue
			}
			if rgb == nil && replacement != nil {
				// Missing artwork and a successfully decoded black cover are distinct.
				rgb = &[3]float64{}
				if lights.usesArtworkAccents() {
					rgb = &[3]float64{.07, .07, .07}
				}
			}
			// A running dmix buffer alone cannot identify the audio owner.
			nativeSource := rgb != nil && (replacement != nil || (mix.pcm != "" && mix.stockPlayerAlone()))
			animated := (airplayLightShow || nativeSource) && mix.pcm != "" && mix.sample(&spectrum, &envelope)
			if (!airplayLightShow && !nativeSource) || (airplayLightShow && !animated) {
				if owned {
					if err := lights.off(ctx); err == nil {
						owned = false
					}
				}
				continue
			}
			if time.Now().UnixNano() >= idleUntil.Load() {
				if lights.fb != nil && owned && lights.off(ctx) != nil {
					continue
				}
				owned = false
				continue
			}
			var colors []string
			if airplayLightShow {
				colors = colorMusic.frame(&spectrum, lights)
				if colors == nil {
					continue
				}
			} else {
				colors = lights.frame(*rgb, &spectrum, animated)
			}
			if err := lights.draw(ctx, colors); err == nil {
				owned = true
				if replacement != nil && replacement != lit && art.color.Load() != nil {
					lit = replacement
					fmt.Fprintf(os.Stderr, "Music Light: track %s: cover colors sent to %d LEDs (animated=%t)\n", replacement.id, lights.count, animated)
				}
			}
		}
	}
}
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	l := luna{strings.TrimRight(os.Getenv("LUNA_API_URL"), "/"), os.Getenv("LUNA_API_TOKEN"), &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if l.url == "" || l.token == "" {
		fmt.Fprintln(os.Stderr, "Start this plugin through Luna")
		os.Exit(1)
	}
	if path := mediaTool(); path != "" {
		limited, cancel := context.WithTimeout(ctx, 3*time.Second)
		_ = exec.CommandContext(limited, path, "recover").Run()
		cancel()
	}
	run(ctx, l)
}
