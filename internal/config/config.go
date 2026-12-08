// Package config loads bootme's configuration file.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/the-maldridge/bootme/internal/profile"
	"github.com/the-maldridge/bootme/plugin"
)

// Config is the top level of the configuration file.
type Config struct {
	Interface     string                 `yaml:"interface"`
	Address       string                 `yaml:"address"`
	Mode          string                 `yaml:"mode"`
	DataDir       string                 `yaml:"data_dir"`
	Loaders       map[plugin.Arch]string `yaml:"loaders"`
	LookupTimeout time.Duration          `yaml:"lookup_timeout"`
	HTTP          Listener               `yaml:"http"`
	TFTP          Listener               `yaml:"tftp"`
	Profiles      profile.Set            `yaml:"profiles"`
	Backends      []yaml.RawMessage      `yaml:"backends"`
}

// Listener is a service's listen address.
type Listener struct {
	Listen string `yaml:"listen"`
}

// Parse strictly decodes and validates a configuration.
func Parse(data []byte) (*Config, error) {
	c := &Config{
		Mode:          "proxy",
		LookupTimeout: 2 * time.Second,
		HTTP:          Listener{Listen: ":8080"},
		TFTP:          Listener{Listen: ":69"},
	}
	if err := yaml.UnmarshalWithOptions(data, c, yaml.Strict()); err != nil {
		return nil, err
	}
	switch {
	case c.Interface == "":
		return nil, errors.New("interface is required")
	case c.DataDir == "":
		return nil, errors.New("data_dir is required")
	case c.Mode != "proxy":
		return nil, fmt.Errorf("unsupported mode %q: only proxy is implemented", c.Mode)
	case c.LookupTimeout <= 0:
		return nil, errors.New("lookup_timeout must be positive")
	case len(c.Backends) == 0:
		return nil, errors.New("at least one backend is required")
	}
	if err := c.Profiles.Validate(); err != nil {
		return nil, err
	}
	for a := range c.Loaders {
		if !a.Valid() {
			return nil, fmt.Errorf("loaders: unknown arch %q", a)
		}
	}
	return c, nil
}

// Load reads a configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// ServerIP is the configured address, or the interface's first IPv4 address.
func (c *Config) ServerIP() (netip.Addr, error) {
	if c.Address != "" {
		a, err := netip.ParseAddr(c.Address)
		if err != nil || !a.Is4() {
			return netip.Addr{}, fmt.Errorf("address %q is not an IPv4 address", c.Address)
		}
		return a, nil
	}
	iface, err := net.InterfaceByName(c.Interface)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("interface %s: %w", c.Interface, err)
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return netip.Addr{}, err
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if v4 := n.IP.To4(); v4 != nil {
				return netip.AddrFrom4([4]byte(v4)), nil
			}
		}
	}
	return netip.Addr{}, fmt.Errorf("interface %s has no IPv4 address", c.Interface)
}

// HTTPBase is the URL clients use to reach our HTTP server.
func (c *Config) HTTPBase(ip netip.Addr) (string, error) {
	_, port, err := net.SplitHostPort(c.HTTP.Listen)
	if err != nil {
		return "", fmt.Errorf("http.listen: %w", err)
	}
	return "http://" + net.JoinHostPort(ip.String(), port), nil
}
