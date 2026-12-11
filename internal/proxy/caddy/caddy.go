// Package caddy runs the embedded Caddy that serves gateway traffic.
package caddy

import (
	"crypto/sha256"
	"errors"
	"net/http"
	"sync"

	"github.com/caddyserver/caddy/v2"
)

// Runtime loads rendered configs into the process-wide Caddy instance.
type Runtime struct {
	mu     sync.Mutex
	last   [sha256.Size]byte
	loaded bool

	// load replaces caddy.Load in tests.
	load func([]byte) error
}

// Load applies cfg unless it is byte-identical to the last loaded config;
// Caddy itself would restart every server for an identical config. On error
// the previous config keeps serving.
func (c *Runtime) Load(cfg []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	sum := sha256.Sum256(cfg)
	if c.loaded && sum == c.last {
		return nil
	}
	load := c.load
	if load == nil {
		load = func(cfg []byte) error { return caddy.Load(cfg, false) }
	}
	if err := load(cfg); err != nil {
		return err
	}
	c.last, c.loaded = sum, true
	return nil
}

// Ready passes once a config has been loaded.
func (c *Runtime) Ready(*http.Request) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded {
		return errors.New("no Caddy config loaded yet")
	}
	return nil
}

func (c *Runtime) Stop() error {
	return caddy.Stop()
}
