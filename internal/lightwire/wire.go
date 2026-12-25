// Package lightwire describes the two local operations available to Luna.
package lightwire

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
)

const Limit = 4096
const LogPrefix = "FM1 "

func Socket(state string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(state)), "airplay.music-light", "lights.sock")
}

type Settings struct {
	Mode       string   `json:"mode"`
	Brightness int      `json:"brightness"`
	Speed      int      `json:"speed"`
	Bass       int      `json:"bass"`
	Spots      int      `json:"spots"`
	Background string   `json:"background"`
	Colors     []string `json:"colors"`
}

func Defaults() Settings {
	return Settings{Mode: "auto", Brightness: 85, Speed: 100, Bass: 100, Spots: 5, Background: "#00011e",
		Colors: []string{"#00d9ff", "#3f6bff", "#b44cff", "#ff3fd4", "#00e59b", "#ffd23f"}}
}

func validColor(s string) bool {
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	_, err := hex.DecodeString(s[1:])
	return err == nil
}

func (s Settings) Valid() bool {
	switch s.Mode {
	case "auto", "cover", "lava", "eq", "off":
	default:
		return false
	}
	if s.Brightness < 5 || s.Brightness > 100 || s.Speed < 25 || s.Speed > 250 || s.Bass < 0 || s.Bass > 200 ||
		s.Spots < 1 || s.Spots > 8 || !validColor(s.Background) || len(s.Colors) != 6 {
		return false
	}
	for _, c := range s.Colors {
		if !validColor(c) {
			return false
		}
	}
	return true
}

type Request struct {
	ID       string    `json:"id"`
	Action   string    `json:"action"`
	Revision string    `json:"revision,omitempty"`
	Settings *Settings `json:"settings,omitempty"`
}

type Reply struct {
	LastWrite   string    `json:"last_write,omitempty"`
	ID          string    `json:"id"`
	Status      int       `json:"status"`
	Model       string    `json:"model,omitempty"`
	LEDs        int       `json:"leds"`
	PCM         bool      `json:"pcm"`
	State       string    `json:"state,omitempty"`
	Revision    string    `json:"revision,omitempty"`
	Settings    *Settings `json:"settings,omitempty"`
	Defaults    *Settings `json:"defaults,omitempty"`
	InvalidFile bool      `json:"invalid_file,omitempty"`
}

func Decode(raw []byte, dst any) error {
	if len(raw) > Limit {
		return errors.New("oversized message")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

func ValidID(s string) bool {
	if len(s) != 32 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
