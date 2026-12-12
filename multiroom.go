package main

import (
	"bytes"
	"regexp"
	"time"
)

// Quasar can leave the last PLAYING snapshot in place after a group pause.
// A RUNNING mixer can also belong to a different sound. Match the local
// follower's stream and let its periodic (~15 s) status expire on log loss.
var followerEvent = regexp.MustCompile(`^\[\d+:\d+\] \[([^\]]+)\] \[multiroom\] \[info\] \[(?:multiroom_slave_player|multiroom_capability)\.cpp:\d+\]\s+(?:(?:MultiroomSlavePlayer\.play:|isMultiroomPlayerPlaying=1 )[^\n]*?\bstream=([0-9]{1,16})(?:[, ]|$)|MultiroomSlavePlayer\.stop\(|isMultiroomPlayerPlaying=0\b)`)

type followerPlayback struct {
	log     logCursor
	id      string
	updated time.Time
}

func readFollowerEvent(line []byte) (string, time.Time, bool) {
	if !bytes.Contains(line, []byte("MultiroomSlavePlayer.")) && !bytes.Contains(line, []byte("isMultiroomPlayerPlaying=")) {
		return "", time.Time{}, false
	}
	event := followerEvent.FindSubmatch(line)
	if event == nil {
		return "", time.Time{}, false
	}
	stamp, err := time.ParseInLocation("2006-01-02 15:04:05.000", string(event[1]), time.UTC)
	return string(event[2]), stamp, err == nil
}

func (p *followerPlayback) playing(path, id string, now time.Time) bool {
	ok := p.log.read(path, func(line []byte) {
		if stream, stamp, valid := readFollowerEvent(line); valid {
			p.id, p.updated = stream, stamp
		}
	})
	if !ok {
		p.id = ""
	}
	return p.live(id, now)
}

func (p *followerPlayback) live(id string, now time.Time) bool {
	age := now.Sub(p.updated)
	return p.id != "" && p.id == id && age >= -time.Second && age <= 40*time.Second
}
