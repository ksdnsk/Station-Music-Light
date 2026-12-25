package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ryysel/Station-Music-Light/internal/lightwire"
)

type lightSnapshot struct {
	lastWrite   string
	settings    lightwire.Settings
	revision    string
	invalidFile bool
}

// Only the socket worker writes settings. The 20 Hz display loop reads
// immutable snapshots, never waiting on filesystem or browser activity.
type lightPanel struct {
	path    string
	model   string
	count   int
	pcm     bool
	current atomic.Pointer[lightSnapshot]
	state   atomic.Value
}

func revision() string {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return ""
	}
	return hex.EncodeToString(token[:])
}

func readLightSettings(path string) (lightwire.Settings, error) {
	var cfg lightwire.Settings
	info, err := os.Lstat(path)
	if err != nil {
		return cfg, err
	}
	if !info.Mode().IsRegular() || info.Size() > lightwire.Limit {
		return cfg, errors.New("invalid settings file")
	}
	f, err := os.Open(path)
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, lightwire.Limit+1))
	if err != nil {
		return cfg, err
	}
	if lightwire.Decode(raw, &cfg) != nil || !cfg.Valid() {
		return cfg, errors.New("invalid light settings")
	}
	return cfg, nil
}

func newLightPanel(state string, o output, pcm bool) *lightPanel {
	p := &lightPanel{model: o.model, count: o.count, pcm: pcm}
	s := &lightSnapshot{settings: lightwire.Defaults(), revision: revision()}
	if state != "" {
		p.path = filepath.Join(state, "lights.json")
		if cfg, err := readLightSettings(p.path); err == nil {
			s.settings = cfg
		} else if !os.IsNotExist(err) {
			s.invalidFile = true
		}
	}
	p.current.Store(s)
	if o.count > 0 {
		p.state.Store("idle")
	} else {
		p.state.Store("unsupported")
	}
	return p
}

func saveLightSettings(path string, cfg lightwire.Settings) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".lights-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(cfg)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (p *lightPanel) handle(req lightwire.Request) lightwire.Reply {
	reply := lightwire.Reply{ID: req.ID, Status: 400}
	if !lightwire.ValidID(req.ID) {
		return reply
	}
	s := p.current.Load()
	switch req.Action {
	case "read":
		if req.Settings != nil || req.Revision != "" {
			return reply
		}
	case "save":
		if req.Settings == nil || !req.Settings.Valid() {
			return reply
		}
		if !lightwire.ValidID(s.revision) || req.Revision != s.revision {
			reply.Status = 409
			return reply
		}
		if p.count == 0 || (!p.pcm && (req.Settings.Mode == "lava" || req.Settings.Mode == "eq")) {
			reply.Status = 422
			return reply
		}
		next := &lightSnapshot{lastWrite: req.ID, settings: *req.Settings, revision: revision()}
		if next.revision == "" || p.path == "" || saveLightSettings(p.path, next.settings) != nil {
			reply.Status = 500
			return reply
		}
		p.current.Store(next)
		s = next
	default:
		return reply
	}
	defaults := lightwire.Defaults()
	return lightwire.Reply{ID: req.ID, Status: 200, State: p.state.Load().(string), Model: p.model, LEDs: p.count, PCM: p.pcm,
		Revision: s.revision, LastWrite: s.lastWrite, Settings: &s.settings, Defaults: &defaults, InvalidFile: s.invalidFile}
}

func (p *lightPanel) serve(c net.Conn) {
	defer c.Close()
	if c.SetDeadline(time.Now().Add(1500*time.Millisecond)) != nil {
		return
	}
	data, err := bufio.NewReaderSize(c, lightwire.Limit+1).ReadSlice('\n')
	if err != nil {
		return
	}
	var req lightwire.Request
	if lightwire.Decode(data[:len(data)-1], &req) != nil {
		return
	}
	// An fsync on busy storage may outlast the request read deadline.
	// Keep the receipt in memory for clients that miss the reply.
	reply := p.handle(req)
	if c.SetWriteDeadline(time.Now().Add(time.Second)) == nil {
		_ = json.NewEncoder(c).Encode(reply)
	}
}

func (p *lightPanel) listen(path string) (func(), error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("light socket path occupied")
		}
		c, err := net.DialTimeout("unix", path, 150*time.Millisecond)
		if err == nil {
			c.Close()
			return nil, errors.New("light panel already running")
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err
		}
		if err = os.Remove(path); err != nil {
			return nil, err
		}
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			p.serve(conn)
		}
	}()
	return func() { listener.Close(); <-done }, nil
}
