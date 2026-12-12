package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

const quasarDir = "/system/vendor/quasar"
const bytesPerSecond = int64(48000 * 2 * 2)
const maxDecoded = bytesPerSecond * 20 * 60

func fullMusicEnabled() bool {
	if state := os.Getenv("LUNA_PLUGIN_STATE"); state != "" {
		if _, err := os.Stat(filepath.Join(state, "light-only")); !os.IsNotExist(err) {
			return false
		}
	}
	_, err := exec.LookPath(quasarDir + "/q")
	return err == nil
}

// Unlink the temporary file immediately. No persistent audio cache, even if
// Luna kills a plugin mid-download. Keep space available for the firmware.
func downloadRecording(ctx context.Context, c *http.Client, rec recording) (*os.File, error) {
	if !publicTrackURL.MatchString(rec.url) && !originalTrackURL.MatchString(rec.url) {
		return nil, fmt.Errorf("unsupported audio store")
	}
	resp, err := publicGet(ctx, c, rec.url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var space syscall.Statfs_t
	if err = syscall.Statfs(os.TempDir(), &space); err != nil {
		return nil, err
	}
	limit := min(int64(32<<20), int64(space.Bavail)*int64(space.Bsize)-(12<<20))
	if limit < 65536 || resp.ContentLength > limit {
		return nil, fmt.Errorf("recording exceeds available space")
	}
	f, err := os.CreateTemp("", "music-light-*.audio")
	if err != nil {
		return nil, err
	}
	if err = os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, limit+1))
	if err == nil && (n < 1024 || n > limit || (resp.ContentLength >= 0 && n != resp.ContentLength)) {
		err = fmt.Errorf("incomplete or oversized recording")
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

type pcmCount struct{ bytes int64 }

func (c *pcmCount) Write(b []byte) (int, error) { c.bytes += int64(len(b)); return len(b), nil }

// Keep a single decoder under pipe backpressure from the first playable frames
// through the final frame. Only ALSA starts after the native pause is confirmed.
type pcmDecoder struct {
	outputStart time.Time
	cmd         *exec.Cmd
	pipe        *os.File
	pcm         io.Reader

	waited bool
}

func startDecoder(ctx context.Context, file *os.File) (*pcmDecoder, error) {
	rd, wr, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer wr.Close()
	cmd := exec.CommandContext(ctx, mediaTool(), "decode")
	cmd.ExtraFiles = []*os.File{file}
	cmd.Stdout = wr
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		rd.Close()
		return nil, err
	}
	return &pcmDecoder{cmd: cmd, pipe: rd, pcm: io.LimitReader(rd, maxDecoded+1)}, nil
}
func (d *pcmDecoder) close() {
	d.pipe.Close()
	if !d.waited {
		_ = d.cmd.Process.Kill()
		_ = d.cmd.Wait()
		d.waited = true
	}
}
func (d *pcmDecoder) eof() error {
	d.pipe.Close()
	err := d.cmd.Wait()
	d.waited = true
	return err
}
func openRecording(ctx context.Context, f *os.File) (*pcmDecoder, error) {
	d, err := startDecoder(ctx, f)
	if err != nil {
		return nil, err
	}
	prefix := make([]byte, bytesPerSecond/4)
	if _, err = io.ReadFull(d.pcm, prefix); err != nil {
		d.close()
		return nil, err
	}
	d.pcm = io.MultiReader(bytes.NewReader(prefix), d.pcm)
	return d, nil
}
func (d *pcmDecoder) duration() (time.Duration, error) {
	n, err := io.Copy(io.Discard, d.pcm)
	if err != nil {
		return 0, err
	}
	if n < bytesPerSecond || n > maxDecoded {
		return 0, fmt.Errorf("invalid PCM length")
	}
	if err = d.eof(); err != nil {
		return 0, err
	}
	return time.Duration(n) * time.Second / time.Duration(bytesPerSecond), nil
}
func (d *pcmDecoder) play(ctx context.Context, offset, duration time.Duration) (int64, error) {
	skip := int64(offset/time.Millisecond) * bytesPerSecond / 1000 // whole stereo sample frames
	if _, err := io.CopyN(io.Discard, d.pcm, skip); err != nil {
		return 0, err
	}
	var count pcmCount
	player := exec.CommandContext(ctx, mediaTool(), "pcm-now")
	player.Stdin = io.TeeReader(d.pcm, &count)
	// aplay handles SIGTERM by aborting and closing the ALSA PCM. Keep a
	// bounded kill fallback for an unresponsive player.
	player.Cancel = func() error { return player.Process.Signal(syscall.SIGTERM) }
	player.WaitDelay = 2 * time.Second
	start := time.Now()
	d.outputStart = start
	if err := player.Run(); err != nil {
		return count.bytes, err
	}
	if err := d.eof(); err != nil {
		return count.bytes, err
	}
	total := skip + count.bytes
	decoded := time.Duration(total) * time.Second / time.Duration(bytesPerSecond)
	if total > maxDecoded || count.bytes == 0 || decoded < duration-150*time.Millisecond || decoded > duration+150*time.Millisecond || time.Since(start)+2*time.Second < decoded-offset {
		return count.bytes, fmt.Errorf("incomplete playback")
	}
	return count.bytes, nil
}

func waitFor(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// q cli accepts text via its interactive prompt. Recheck the selected item
// immediately before the actual submission, not merely before starting q.
func quasarText(parent context.Context, word string, allowed func() bool) error {
	if word == "пауза" {
		return quasarPause(parent, allowed)
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, quasarDir+"/q", "cli")
	cmd.Dir = quasarDir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/tmp", "LANG=C"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	if err = cmd.Start(); err != nil {
		return err
	}
	if !waitFor(ctx, 500*time.Millisecond) {
		err = ctx.Err()
	} else {
		_, err = io.WriteString(input, "q\n")
	}
	if err == nil {
		if !waitFor(ctx, 350*time.Millisecond) {
			err = ctx.Err()
		} else if !allowed() {
			err = fmt.Errorf("selection changed before command")
		} else {
			_, err = io.WriteString(input, word+"\n")
		}
	}
	if err != nil {
		cancel()
	} else {
		if word == "пауза" {
			deadline := time.Now().Add(800 * time.Millisecond)
			for time.Now().Before(deadline) && !nativeTrack().quiet() && waitFor(ctx, 50*time.Millisecond) {
			}
		} else {
			waitFor(ctx, 800*time.Millisecond)
		}
		_, _ = io.WriteString(input, "x\n")
	}
	input.Close()
	exit := cmd.Wait()
	if err != nil {
		return err
	}
	return exit
}
