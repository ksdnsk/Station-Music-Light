package main

// The stock animator also writes this framebuffer. Only paint over a blank
// frame or our own last frame, and yield as soon as the firmware draws.
import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
)

const (
	station2FBPath    = "/dev/fb0"
	station2FBSize    = "/sys/class/graphics/fb0/virtual_size"
	station2FBDepth   = "/sys/class/graphics/fb0/bits_per_pixel"
	station2LEDs      = 89
	station2PanelLEDs = 84
)

type framebufferLED struct {
	mu            sync.Mutex
	file          *os.File
	bytesPerPixel int
	lastFrame     []byte
}

var errFramebufferBusy = errors.New("station ring is owned by the firmware")

func openStation2LED() (*framebufferLED, error) {
	return openFramebufferLED(station2FBPath, station2FBSize, station2FBDepth)
}

// openFramebufferLED verifies the exact Station 2 geometry before exposing the
// device. Tests substitute temporary paths.
func openFramebufferLED(path, sizePath, depthPath string) (*framebufferLED, error) {
	size, err := os.ReadFile(sizePath)
	if err != nil {
		return nil, err
	}
	if geometry := strings.TrimSpace(string(size)); geometry != "89,1" {
		return nil, fmt.Errorf("unexpected Station 2 framebuffer geometry %q", geometry)
	}
	depth, err := os.ReadFile(depthPath)
	if err != nil {
		return nil, err
	}
	bytesPerPixel := 0
	switch strings.TrimSpace(string(depth)) {
	case "24":
		bytesPerPixel = 3
	case "32":
		bytesPerPixel = 4
	default:
		return nil, fmt.Errorf("unsupported Station 2 framebuffer depth %q", strings.TrimSpace(string(depth)))
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	return &framebufferLED{file: f, bytesPerPixel: bytesPerPixel}, nil
}

func station2FrameFromColors(colors []string) ([]byte, error) {
	if len(colors) != station2LEDs {
		return nil, fmt.Errorf("Station 2 needs %d LED colours, got %d", station2LEDs, len(colors))
	}
	frame := make([]byte, 0, station2LEDs*3)
	for _, color := range colors {
		r, g, b, err := parseStation2Color(color)
		if err != nil {
			return nil, err
		}
		frame = append(frame, r, g, b)
	}
	return frame, nil
}

func parseStation2Color(value string) (byte, byte, byte, error) {
	if len(value) != 7 || value[0] != '#' {
		return 0, 0, 0, fmt.Errorf("invalid LED colour %q", value)
	}
	n, err := strconv.ParseUint(value[1:], 16, 24)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("invalid LED colour %q", value)
	}
	return byte(n >> 16), byte(n >> 8), byte(n), nil
}

func (f *framebufferLED) encodeRGB(frame []byte) ([]byte, error) {
	if len(frame) != station2LEDs*3 {
		return nil, fmt.Errorf("unexpected Station 2 LED frame length %d", len(frame))
	}
	pixels := make([]byte, 0, station2LEDs*f.bytesPerPixel)
	for i := 0; i < len(frame); i += 3 {
		r, g, b := frame[i], frame[i+1], frame[i+2]
		if f.bytesPerPixel == 4 {
			// The LED panel is 84 RGBW dies plus the logo row: the FPGA takes
			// the four pixel bytes as R, G, B, W, not as little-endian XRGB.
			// Writing 0xff into the fourth byte lit the white die at full
			// power and washed every colour out; the stock animator keeps it 0.
			pixels = append(pixels, r, g, b, 0x00)
		} else {
			pixels = append(pixels, r, g, b)
		}
	}
	return pixels, nil
}

// A black RGBW framebuffer includes the fourth (white) channel.
func (f *framebufferLED) currentFrame() ([]byte, error) {
	if f.file == nil {
		return nil, os.ErrClosed
	}
	pixels := make([]byte, station2LEDs*f.bytesPerPixel)
	_, err := f.file.ReadAt(pixels, 0)
	return pixels, err
}

func (f *framebufferLED) writePixels(pixels []byte) error {
	n, err := f.file.WriteAt(pixels, 0)
	if err != nil {
		return err
	}
	if n != len(pixels) {
		return io.ErrShortWrite
	}
	return nil
}

func (f *framebufferLED) Colors(_ context.Context, colors []string) error {
	frame, err := station2FrameFromColors(colors)
	if err != nil {
		return err
	}
	pixels, err := f.encodeRGB(frame)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	current, err := f.currentFrame()
	if err != nil {
		return err
	}
	// The firmware may animate just the five logo LEDs. Keep using the
	// whole frame when free, but yield the logo independently of the panel.
	panel := station2PanelLEDs * f.bytesPerPixel
	main := current[:panel]
	if !bytes.HasPrefix(f.lastFrame, main) && len(bytes.Trim(main, "\x00")) != 0 {
		f.lastFrame = nil
		return errFramebufferBusy
	}
	if !bytes.Equal(current, f.lastFrame) && (f.lastFrame != nil || len(bytes.Trim(current[panel:], "\x00")) != 0) {
		current, pixels = main, pixels[:panel]
	}
	if !bytes.Equal(current, pixels) {
		if err := f.writePixels(pixels); err != nil {
			return err
		}
	}
	f.lastFrame = pixels
	return nil
}

// Keep the cover visible only while the music renderer has no main-panel
// frame. The five logo pixels are owned by the firmware, including during
// a music handoff. Treat the RGBW white channel as illuminated too.
func (f *framebufferLED) fillMusicGap(rgb [3]float64) (bool, error) {
	return f.fillMusicGapAt(rgb, .35)
}

func (f *framebufferLED) fillMusicGapAt(rgb [3]float64, gain float64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	current, err := f.currentFrame()
	if err != nil {
		return false, err
	}
	main := current[:station2PanelLEDs*f.bytesPerPixel]
	if !bytes.HasPrefix(current, f.lastFrame) || f.lastFrame == nil {
		f.lastFrame = nil
		if len(bytes.Trim(main, "\x00")) != 0 {
			return false, nil
		}
	}
	peak := max(rgb[0], rgb[1], rgb[2])
	if peak <= 0 {
		return false, f.releaseLocked()
	}
	pixel := make([]byte, f.bytesPerPixel)
	for i, v := range rgb {
		pixel[i] = byte(gain * 255 * v / peak)
	}
	fill := bytes.Repeat(pixel, station2PanelLEDs)
	if !bytes.Equal(main, fill) {
		if err := f.writePixels(fill); err != nil {
			return false, err
		}
	}
	f.lastFrame = fill
	return true, nil
}

func (f *framebufferLED) releaseLocked() error {
	if f.lastFrame == nil {
		return nil
	}
	current, err := f.currentFrame()
	if err != nil {
		return err
	}
	// The firmware may have started a logo animation after our final
	// full frame. In that case release only an unchanged main panel.
	panel := station2PanelLEDs * f.bytesPerPixel
	if len(f.lastFrame) > panel && !bytes.Equal(current, f.lastFrame) {
		f.lastFrame = f.lastFrame[:panel]
	}
	if bytes.HasPrefix(current, f.lastFrame) {
		current = current[:len(f.lastFrame)]
		clear(current)
		if err := f.writePixels(current); err != nil {
			return err
		}
	}
	f.lastFrame = nil
	return nil
}

func (f *framebufferLED) Release(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.releaseLocked()
}

func (f *framebufferLED) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.file == nil {
		return nil
	}
	err := errors.Join(f.releaseLocked(), f.file.Close())
	f.file = nil
	return err
}
