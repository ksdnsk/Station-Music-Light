package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// Station-airplay holds a write lock only while its receiver is playing.
// F_GETLK does not acquire anything: it cannot delay the sender's takeover.
func airplayPlaying(path string) bool {
	playing, _ := airplayDisplay(path)
	return playing
}

// Only an explicit one-byte lock from a receiver with LEDs disabled
// permits the optional Station 2 visualizer. Older receivers lock to EOF.
func airplayDisplay(path string) (playing, external bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return false, false
	}
	defer f.Close()
	lock := unix.Flock_t{Type: unix.F_RDLCK}
	if unix.FcntlFlock(f.Fd(), unix.F_GETLK, &lock) != nil || lock.Type != unix.F_WRLCK {
		return false, false
	}
	return true, lock.Start == 0 && lock.Len == 1
}

const airplayLockPath = "/run/station-airplay/playback.lock"

func replacementTrack() musicTrack {
	if airplayPlaying(airplayLockPath) {
		return musicTrack{state: "airplay"}
	}
	return nativeTrack()
}
