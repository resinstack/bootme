// Package profile holds the named boot profiles from the configuration.
package profile

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"

	"github.com/the-maldridge/bootme/internal/boot"
	"github.com/the-maldridge/bootme/plugin"
)

// Target is what a profile boots on one architecture.
type Target struct {
	Kernel   string   `yaml:"kernel"`
	Initrd   []string `yaml:"initrd"`
	Cmdline  string   `yaml:"cmdline"`
	Script   string   `yaml:"script"`
	BootFile string   `yaml:"bootfile"`
}

// Profile is a named boot target with optional per-arch overrides.
type Profile struct {
	Kernel   string                 `yaml:"kernel"`
	Initrd   []string               `yaml:"initrd"`
	Cmdline  string                 `yaml:"cmdline"`
	Script   string                 `yaml:"script"`
	BootFile string                 `yaml:"bootfile"`
	Arch     map[plugin.Arch]Target `yaml:"arch"`
}

// forArch applies the per-arch override. Overriding script or bootfile replaces
// the whole target; overriding kernel keeps the base initrd and cmdline.
func (p Profile) forArch(a plugin.Arch) plugin.Decision {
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

func empty(d plugin.Decision) bool {
	return d.Kernel == "" && d.Script == "" && d.BootFile == "" && d.Cmdline == "" && len(d.Initrd) == 0
}

// Set is the configured profiles by name.
type Set map[string]Profile

// Validate rejects profiles that could not boot anything coherent.
func (s Set) Validate() error {
	for _, name := range slices.Sorted(maps.Keys(s)) {
		p := s[name]
		for a := range p.Arch {
			if !a.Valid() {
				return fmt.Errorf("profile %q: unknown arch %q", name, a)
			}
		}
		usable := 0
		for _, a := range plugin.Arches {
			d := p.forArch(a)
			if empty(d) {
				continue
			}
			if err := d.Validate(); err != nil {
				return fmt.Errorf("profile %q, arch %s: %w", name, a, err)
			}
			usable++
		}
		if usable == 0 {
			return fmt.Errorf("profile %q boots nothing", name)
		}
	}
	return nil
}

// Resolve returns what the named profile boots on arch. Neither failure is
// plugin.ErrNoMatch: a backend has claimed the host, so nothing else may boot it.
func (s Set) Resolve(name string, arch plugin.Arch) (plugin.Decision, error) {
	p, ok := s[name]
	if !ok {
		return plugin.Decision{}, fmt.Errorf("unknown profile %q", name)
	}
	d := p.forArch(arch)
	if empty(d) {
		return plugin.Decision{}, fmt.Errorf("profile %q has nothing for arch %s", name, arch)
	}
	return d, nil
}

// Check reports missing files and broken templates.
func (s Set) Check(data fs.FS) []error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(s)) {
		seen := map[string]bool{}
		add := func(err error) {
			if err != nil && !seen[err.Error()] {
				seen[err.Error()] = true
				errs = append(errs, fmt.Errorf("profile %q: %w", name, err))
			}
		}
		for _, a := range plugin.Arches {
			d := s[name].forArch(a)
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
