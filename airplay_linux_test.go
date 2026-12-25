package main

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPlayingReceiverLock(t *testing.T) {
	path := os.Getenv("TEST_AIRPLAY_LOCK")
	if path == "" {
		t.Skip("subprocess only")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lock := unix.Flock_t{Type: unix.F_WRLCK}
	if os.Getenv("TEST_EXTERNAL_DISPLAY") == "1" {
		lock.Len = 1
	}
	if err = unix.FcntlFlock(f.Fd(), unix.F_SETLK, &lock); err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString("playing\n")
	var stop [1]byte
	os.Stdin.Read(stop[:])
}

func TestAirPlayInterruptsReplacementWithoutAdvancingOrResuming(t *testing.T) {
	path := t.TempDir() + "/playback.lock"
	if airplayPlaying(path) {
		t.Fatal("absent receiver considered active")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPlayingReceiverLock$")
	cmd.Env = append(os.Environ(), "TEST_AIRPLAY_LOCK="+path)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	track := musicTrack{id: "42", state: "active"}
	stock := track
	var commands []string
	p := fullPlayer{func() musicTrack {
		if airplayPlaying(path) {
			return musicTrack{state: "airplay"}
		}
		return stock
	}, func(_ context.Context, word string, allowed func() bool) error {
		if !allowed() {
			t.Fatal("unexpected command")
		}
		commands = append(commands, word)
		stock = musicTrack{state: "paused"}
		return nil
	}, new(nativeArtwork), new(atomic.Uint64)}
	err = p.takeOver(ctx, track, func() bool { return true }, func(play context.Context) error {
		if err := cmd.Start(); err != nil {
			return err
		}
		line, err := bufio.NewReader(output).ReadString('\n')
		if err != nil || line != "playing\n" {
			return os.ErrInvalid
		}
		<-play.Done()
		return play.Err()
	})
	input.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if err != nil || ctx.Err() != nil || !slices.Equal(commands, []string{"пауза"}) || p.art.replacement.Load() != nil {
		t.Fatalf("commands=%v err=%v ctx=%v", commands, err, ctx.Err())
	}
	if airplayPlaying(path) {
		t.Fatal("receiver exit left stale ownership")
	}
}

func TestAirPlayDisplayRequiresHandoff(t *testing.T) {
	for _, delegate := range []string{"0", "1"} {
		path := t.TempDir() + "/playback.lock"
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPlayingReceiverLock$")
		cmd.Env = append(os.Environ(), "TEST_AIRPLAY_LOCK="+path, "TEST_EXTERNAL_DISPLAY="+delegate)
		input, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		output, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		_, err = bufio.NewReader(output).ReadString(10)
		active, external := airplayDisplay(path)
		input.Close()
		if e := cmd.Wait(); e != nil || err != nil || !active || external != (delegate == "1") {
			t.Fatal(e, err, active, external)
		}
		if active, external := airplayDisplay(path); active || external {
			t.Fatal("stale lock")
		}
	}
}
