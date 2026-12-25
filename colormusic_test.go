package main

import (
	"os"
	"testing"
	"time"
)

func TestColorMusicExplicitOptIn(t *testing.T) {
	t.Setenv("LUNA_PLUGIN_STATE", t.TempDir())
	v := newColorMusicVisualizer()
	if v.enabled() {
		t.Fatal("default must yield to AirPlay")
	}
	if err := os.WriteFile(v.cfgPath, []byte(`{"enabled":true,"background":"bad","colors":["#000000"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	v.cfgAt = time.Time{}
	f := v.frame(&spectrum{}, output{model: "yandexstation_2", count: 89})
	if len(f) != 89 || f[88] != "#000116" {
		t.Fatal("fallback background", f)
	}
	if err := os.Remove(v.cfgPath); err != nil {
		t.Fatal(err)
	}
	v.cfgAt = time.Time{}
	if v.enabled() {
		t.Fatal("effect still active after deleting configuration")
	}
}
