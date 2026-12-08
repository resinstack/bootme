// Package backend builds the configured backends and chains them.
package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"slices"

	"github.com/goccy/go-yaml"

	"github.com/the-maldridge/bootme/internal/profile"
	"github.com/the-maldridge/bootme/plugin"
)

// Env is what a backend factory gets besides its configuration.
type Env struct {
	HTTPBase string
	Log      *slog.Logger
	// Profiles are the configured profiles, which decisions may name.
	Profiles profile.Set
}

// Factory builds a backend from its YAML block, including the "type" key.
// Backends that hold resources also implement io.Closer.
type Factory func(ctx context.Context, config []byte, env Env) (plugin.Backend, error)

// Checker is implemented by backends that can look for likely mistakes against
// the data directory. Problems are warnings, not startup failures.
type Checker interface {
	Check(data fs.FS) []error
}

var factories = map[string]Factory{}

// Register makes a backend type available. Call it from init.
func Register(name string, f Factory) { factories[name] = f }

// Decode strictly decodes a backend's YAML block into v.
func Decode(config []byte, v any) error {
	return yaml.UnmarshalWithOptions(config, v, yaml.Strict())
}

// Chain asks backends in order and resolves the profiles they name. It
// implements plugin.Backend.
type Chain struct {
	// Profiles resolves decisions that name a profile.
	Profiles profile.Set

	names    []string
	backends []plugin.Backend
}

// Add appends a backend to the chain.
func (c *Chain) Add(name string, b plugin.Backend) {
	c.names = append(c.names, name)
	c.backends = append(c.backends, b)
}

// New builds a chain from raw backend configurations.
func New(ctx context.Context, configs []yaml.RawMessage, env Env) (*Chain, error) {
	c := &Chain{Profiles: env.Profiles}
	for i, raw := range configs {
		var head struct {
			Type string `yaml:"type"`
		}
		if err := yaml.Unmarshal(raw, &head); err != nil {
			c.Close()
			return nil, fmt.Errorf("backend %d: %w", i, err)
		}
		f, ok := factories[head.Type]
		if !ok {
			c.Close()
			return nil, fmt.Errorf("backend %d: unknown type %q", i, head.Type)
		}
		name := fmt.Sprintf("%d:%s", i, head.Type)
		benv := env
		benv.Log = env.Log.With("backend", name)
		b, err := f(ctx, raw, benv)
		if err != nil {
			c.Close()
			return nil, fmt.Errorf("backend %s: %w", name, err)
		}
		c.Add(name, b)
	}
	return c, nil
}

// Lookup returns the first answer. Only ErrNoMatch falls through: a failing
// backend must not let a later one boot the host into something else.
func (c *Chain) Lookup(ctx context.Context, r *plugin.Request) (plugin.Decision, error) {
	for i, b := range c.backends {
		d, err := b.Lookup(ctx, r)
		if errors.Is(err, plugin.ErrNoMatch) {
			continue
		}
		if err == nil {
			err = d.Validate()
		}
		if err == nil && r.Arch == "" {
			// Not netbooting: only the address matters, and a problem with
			// the host's boot profile must not cost it that.
			return plugin.Decision{Lease: d.Lease}, nil
		}
		if err == nil && d.Profile != "" {
			d, err = c.resolve(d, r.Arch)
		}
		if err != nil {
			return plugin.Decision{}, fmt.Errorf("backend %s: %w", c.names[i], err)
		}
		return d, nil
	}
	return plugin.Decision{}, plugin.ErrNoMatch
}

func (c *Chain) resolve(d plugin.Decision, arch plugin.Arch) (plugin.Decision, error) {
	out, err := c.Profiles.Resolve(d.Profile, arch)
	if err != nil {
		return plugin.Decision{}, err
	}
	out.Lease = d.Lease
	return out, nil
}

// Check looks for likely mistakes in the profiles and backends.
func (c *Chain) Check(data fs.FS) []error {
	errs := c.Profiles.Check(data)
	for i, b := range c.backends {
		if ck, ok := b.(Checker); ok {
			for _, err := range ck.Check(data) {
				errs = append(errs, fmt.Errorf("backend %s: %w", c.names[i], err))
			}
		}
	}
	return errs
}

// Close shuts down backends in reverse order.
func (c *Chain) Close() error {
	var errs []error
	for _, b := range slices.Backward(c.backends) {
		if cl, ok := b.(io.Closer); ok {
			errs = append(errs, cl.Close())
		}
	}
	return errors.Join(errs...)
}
