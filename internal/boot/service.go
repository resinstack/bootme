// Package boot turns a backend's decision into the next step for a client.
package boot

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/the-maldridge/bootme/plugin"
)

// DefaultLoaders are the iPXE file names expected in the data directory.
var DefaultLoaders = map[plugin.Arch]string{
	plugin.ArchBIOS:     "undionly.kpxe",
	plugin.ArchEFIX8664: "ipxe.efi",
	plugin.ArchEFIARM64: "ipxe-arm64.efi",
}

const cacheTTL = 5 * time.Minute

// ErrUnknownHost means no iPXE client with that MAC was offered a script
// recently.
var ErrUnknownHost = errors.New("no recent DHCP exchange for this host")

type entry struct {
	decision plugin.Decision
	arch     plugin.Arch
	expires  time.Time
}

// Service picks each boot stage and remembers decisions for the script fetch.
type Service struct {
	backend  plugin.Backend
	loaders  map[plugin.Arch]string
	httpBase string
	timeout  time.Duration
	now      func() time.Time

	mu    sync.Mutex
	cache map[string]entry
}

// New returns a Service. overrides replace entries of DefaultLoaders.
func New(b plugin.Backend, overrides map[plugin.Arch]string, httpBase string, timeout time.Duration) *Service {
	loaders := maps.Clone(DefaultLoaders)
	maps.Copy(loaders, overrides)
	return &Service{
		backend:  b,
		loaders:  loaders,
		httpBase: httpBase,
		timeout:  timeout,
		now:      time.Now,
		cache:    map[string]entry{},
	}
}

// Loaders returns the loader file name for each arch.
func (s *Service) Loaders() map[plugin.Arch]string { return s.loaders }

func (s *Service) lookup(ctx context.Context, r *plugin.Request) (plugin.Decision, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	// Run in a goroutine so a backend that ignores ctx cannot stall a reply.
	type result struct {
		d   plugin.Decision
		err error
	}
	ch := make(chan result, 1)
	go func() {
		d, err := s.backend.Lookup(ctx, r)
		ch <- result{d, err}
	}()
	select {
	case res := <-ch:
		return res.d, res.err
	case <-ctx.Done():
		return plugin.Decision{}, fmt.Errorf("backend lookup: %w", ctx.Err())
	}
}

// BootFile returns what to put in the DHCP reply for this client: the iPXE
// loader for firmware, or the script URL for iPXE.
func (s *Service) BootFile(ctx context.Context, r *plugin.Request) (string, error) {
	d, err := s.lookup(ctx, r)
	if err != nil {
		return "", err
	}
	if d.BootFile != "" {
		return d.BootFile, nil
	}
	if !r.IPXE {
		return s.loaders[r.Arch], nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for mac, e := range s.cache {
		if now.After(e.expires) {
			delete(s.cache, mac)
		}
	}
	s.cache[r.MAC] = entry{decision: d, arch: r.Arch, expires: now.Add(cacheTTL)}
	return s.httpBase + "/ipxe/" + r.MAC, nil
}

// Script renders the iPXE script for a MAC that was recently offered one.
func (s *Service) Script(mac string) (string, error) {
	s.mu.Lock()
	e, ok := s.cache[mac]
	s.mu.Unlock()
	if !ok || s.now().After(e.expires) {
		return "", ErrUnknownHost
	}
	return Render(e.decision, Vars{HTTPBase: s.httpBase, MAC: mac, Arch: e.arch})
}

// Preview returns what a host would be given, without touching the cache.
// script is empty when the decision is a plain boot file.
func (s *Service) Preview(ctx context.Context, r plugin.Request) (bootFile, script string, err error) {
	r.IPXE = false
	d, err := s.lookup(ctx, &r)
	if err != nil {
		return "", "", err
	}
	if d.BootFile != "" {
		return d.BootFile, "", nil
	}
	ipxe := r
	ipxe.IPXE = true
	ipxe.UserClasses = []string{"iPXE"}
	d, err = s.lookup(ctx, &ipxe)
	if err != nil {
		return "", "", fmt.Errorf("iPXE stage: %w", err)
	}
	if d.BootFile != "" {
		return s.loaders[r.Arch], "", fmt.Errorf("iPXE stage returns boot file %q", d.BootFile)
	}
	script, err = Render(d, Vars{HTTPBase: s.httpBase, MAC: r.MAC, Arch: r.Arch})
	return s.loaders[r.Arch], script, err
}
