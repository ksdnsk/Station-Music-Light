package main

import (
	_ "embed"
	"encoding/json"
	"strings"
	"unicode"
)

// Snapshot of Station-airplay's source/transport_dictionary.json (43700c8).
// Ship the exact phrases in the ELF: Luna supplies transcripts, not actions,
// and Full Music must also work when no AirPlay package is installed.
//
//go:embed transport_dictionary.json
var transportJSON []byte

var transportCommands = func() map[string]string {
	var commands map[string]string
	if err := json.Unmarshal(transportJSON, &commands); err != nil {
		panic(err)
	}
	return commands
}()

func normalizedWords(text string) string {
	text = strings.ReplaceAll(text, "%", " процентов ")
	text = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return unicode.ToLower(r)
		}
		return ' '
	}, text)
	return strings.Join(strings.Fields(text), " ")
}

func commandPhrase(text string) string {
	return strings.TrimPrefix(normalizedWords(text), "алиса ")
}

func playbackIntent(text string) string {
	phrase := commandPhrase(text)
	if volumeAction(phrase) != "" {
		return "volume"
	}
	switch phrase {
	case "продолжи везде", "продолжай везде", "продолжи музыку везде", "продолжай музыку везде", "продолжи на всех колонках":
		return "play-everywhere"
	}
	action := transportCommands[phrase]
	if action == "Pause" {
		return "stop"
	}
	return strings.ToLower(action)
}
