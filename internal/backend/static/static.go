// Package static is a backend with hosts written in the configuration.
package static

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/the-maldridge/bootme/internal/backend"
	"github.com/the-maldridge/bootme/internal/profile"
	"github.com/the-maldridge/bootme/plugin"
)

func init() {
	backend.Register("static", func(_ context.Context, config []byte, env backend.Env) (plugin.Backend, error) {
		return New(config, env.Profiles)
	})
}

type config struct {
	Type  string `yaml:"type"`
	Hosts []struct {
		MAC     string `yaml:"mac"`
		UUID    string `yaml:"uuid"`
		Profile string `yaml:"profile"`
	} `yaml:"hosts"`
	Default string `yaml:"default"`
}

// Backend maps hosts to profile names.
type Backend struct {
	macs     map[string]string
	uuids    map[string]string
	fallback string
}

// New parses a static backend configuration. Every profile it names must be in
// profiles.
func New(raw []byte, profiles profile.Set) (*Backend, error) {
	var c config
	if err := backend.Decode(raw, &c); err != nil {
		return nil, err
	}
	b := &Backend{macs: map[string]string{}, uuids: map[string]string{}, fallback: c.Default}

	known := func(name string) error {
		if _, ok := profiles[name]; !ok {
			return fmt.Errorf("unknown profile %q", name)
		}
		return nil
	}
	if c.Default != "" {
		if err := known(c.Default); err != nil {
			return nil, fmt.Errorf("default: %w", err)
		}
	}
	for i, h := range c.Hosts {
		if err := known(h.Profile); err != nil {
			return nil, fmt.Errorf("host %d: %w", i, err)
		}
		if h.MAC == "" && h.UUID == "" {
			return nil, fmt.Errorf("host %d: needs mac or uuid", i)
		}
		if h.MAC != "" {
			hw, err := net.ParseMAC(h.MAC)
			if err != nil {
				return nil, fmt.Errorf("host %d: %w", i, err)
			}
			if _, dup := b.macs[hw.String()]; dup {
				return nil, fmt.Errorf("host %d: duplicate mac %s", i, hw)
			}
			b.macs[hw.String()] = h.Profile
		}
		if h.UUID != "" {
			u := strings.ToLower(h.UUID)
			if _, dup := b.uuids[u]; dup {
				return nil, fmt.Errorf("host %d: duplicate uuid %s", i, u)
			}
			b.uuids[u] = h.Profile
		}
	}
	return b, nil
}

// Lookup matches by MAC, then UUID, then the default profile.
func (b *Backend) Lookup(_ context.Context, r *plugin.Request) (plugin.Decision, error) {
	name, ok := b.macs[r.MAC]
	if !ok && r.UUID != "" {
		name, ok = b.uuids[strings.ToLower(r.UUID)]
	}
	if !ok {
		name = b.fallback
	}
	if name == "" {
		return plugin.Decision{}, plugin.ErrNoMatch
	}
	return plugin.Decision{Profile: name}, nil
}
