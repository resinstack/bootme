// Package static is a backend with hosts and profiles written in the
// configuration.
package static

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"slices"
	"strings"

	"github.com/the-maldridge/bootme/internal/backend"
	"github.com/the-maldridge/bootme/internal/boot"
	"github.com/the-maldridge/bootme/plugin"
)

func init() {
	backend.Register("static", func(_ context.Context, config []byte, _ backend.Env) (plugin.Backend, error) {
		return New(config)
	})
}

type target struct {
	Kernel   string   `yaml:"kernel"`
	Initrd   []string `yaml:"initrd"`
	Cmdline  string   `yaml:"cmdline"`
	Script   string   `yaml:"script"`
	BootFile string   `yaml:"bootfile"`
}

type profile struct {
	Kernel   string                 `yaml:"kernel"`
	Initrd   []string               `yaml:"initrd"`
	Cmdline  string                 `yaml:"cmdline"`
	Script   string                 `yaml:"script"`
	BootFile string                 `yaml:"bootfile"`
	Arch     map[plugin.Arch]target `yaml:"arch"`
}

// forArch applies the per-arch override. Overriding script or bootfile replaces
// the whole target; overriding kernel keeps the base initrd and cmdline.
func (p profile) forArch(a plugin.Arch) plugin.Decision {
	d := plugin.Decision{Kernel: p.Kernel, Initrd: p.Initrd, Cmdline: p.Cmdline, Script: p.Script, BootFile: p.BootFile}
	o, ok := p.Arch[a]
	if !ok {
		return d
	}
	switch {
	case o.Script != "" || o.BootFile != "":
		return plugin.Decision{Kernel: o.Kernel, Initrd: o.Initrd, Cmdline: o.Cmdline, Script: o.Script, BootFile: o.BootFile}
	case o.Kernel != "":
		d.Kernel, d.Script, d.BootFile = o.Kernel, "", ""
	}
	if o.Initrd != nil {
		d.Initrd = o.Initrd
	}
	if o.Cmdline != "" {
		d.Cmdline = o.Cmdline
	}
	return d
}

type config struct {
	Type     string             `yaml:"type"`
	Profiles map[string]profile `yaml:"profiles"`
	Hosts    []struct {
		MAC     string `yaml:"mac"`
		UUID    string `yaml:"uuid"`
		Profile string `yaml:"profile"`
	} `yaml:"hosts"`
	Default string `yaml:"default"`
}

// Backend answers from its configuration.
type Backend struct {
	profiles map[string]profile
	macs     map[string]string
	uuids    map[string]string
	fallback string
}

func empty(d plugin.Decision) bool {
	return d.Kernel == "" && d.Script == "" && d.BootFile == "" && d.Cmdline == "" && len(d.Initrd) == 0
}

// New parses and validates a static backend configuration.
func New(raw []byte) (*Backend, error) {
	var c config
	if err := backend.Decode(raw, &c); err != nil {
		return nil, err
	}
	b := &Backend{profiles: c.Profiles, macs: map[string]string{}, uuids: map[string]string{}, fallback: c.Default}

	for name, p := range c.Profiles {
		for a := range p.Arch {
			if !a.Valid() {
				return nil, fmt.Errorf("profile %q: unknown arch %q", name, a)
			}
		}
		usable := 0
		for _, a := range plugin.Arches {
			d := p.forArch(a)
			if empty(d) {
				continue
			}
			if err := d.Validate(); err != nil {
				return nil, fmt.Errorf("profile %q, arch %s: %w", name, a, err)
			}
			usable++
		}
		if usable == 0 {
			return nil, fmt.Errorf("profile %q boots nothing", name)
		}
	}

	known := func(name string) error {
		if _, ok := c.Profiles[name]; !ok {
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
	d := b.profiles[name].forArch(r.Arch)
	if empty(d) {
		// Not ErrNoMatch: the host is ours, and a later backend must not
		// boot it into something else.
		return plugin.Decision{}, fmt.Errorf("profile %q has nothing for arch %s", name, r.Arch)
	}
	return d, nil
}

// Check reports missing files and broken templates.
func (b *Backend) Check(data fs.FS) []error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(b.profiles)) {
		seen := map[string]bool{}
		add := func(err error) {
			if err != nil && !seen[err.Error()] {
				seen[err.Error()] = true
				errs = append(errs, fmt.Errorf("profile %q: %w", name, err))
			}
		}
		for _, a := range plugin.Arches {
			d := b.profiles[name].forArch(a)
			if empty(d) {
				continue
			}
			for _, ref := range append([]string{d.Kernel, d.BootFile}, d.Initrd...) {
				if ref == "" || boot.IsURL(ref) {
					continue
				}
				if _, err := fs.Stat(data, boot.DataPath(ref)); err != nil {
					add(errors.New("missing file " + ref))
				}
			}
			add(boot.CheckTemplate(d.Cmdline))
			add(boot.CheckTemplate(d.Script))
		}
	}
	return errs
}
