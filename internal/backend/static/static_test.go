package static

import (
	"context"
	"errors"
	"testing"

	"github.com/the-maldridge/bootme/internal/profile"
	"github.com/the-maldridge/bootme/plugin"
)

var profiles = profile.Set{"p": {Kernel: "k"}, "d": {Kernel: "d"}}

func TestAddresses(t *testing.T) {
	b, err := New([]byte(`
type: static
hosts:
  - { mac: "52:54:00:00:00:01", uuid: AA, address: 10.0.0.11/24, hostname: one, profile: p }
  - { mac: "52:54:00:00:00:02", address: 10.0.0.12/24 }
default: d
`), profiles)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		mac, uuid, profile, address string
	}{
		"address and profile":   {"52:54:00:00:00:01", "", "p", "10.0.0.11/24"},
		"address only":          {"52:54:00:00:00:02", "", "", "10.0.0.12/24"},
		"uuid gives no address": {"52:54:00:00:00:09", "aa", "p", ""},
		"default":               {"52:54:00:00:00:09", "", "d", ""},
	} {
		d, err := b.Lookup(context.Background(), &plugin.Request{MAC: tc.mac, UUID: tc.uuid})
		address := ""
		if d.Lease != nil {
			address = d.Lease.Address
		}
		if err != nil || d.Profile != tc.profile || address != tc.address || d.Validate() != nil {
			t.Errorf("%s: %+v %q %v", name, d, address, err)
		}
	}
}

func TestUnknownHost(t *testing.T) {
	b, err := New([]byte("type: static"), profiles)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Lookup(context.Background(), &plugin.Request{MAC: "52:54:00:00:00:01"}); !errors.Is(err, plugin.ErrNoMatch) {
		t.Errorf("got %v", err)
	}
}

func TestRejected(t *testing.T) {
	for name, hosts := range map[string]string{
		"neither profile nor address": `[{ mac: "52:54:00:00:00:01" }]`,
		"bare address":                `[{ mac: "52:54:00:00:00:01", address: 10.0.0.1 }]`,
		"IPv6":                        `[{ mac: "52:54:00:00:00:01", address: "fd00::1/64" }]`,
		"address without mac":         `[{ uuid: aa, address: 10.0.0.1/24 }]`,
		"hostname without address":    `[{ mac: "52:54:00:00:00:01", profile: p, hostname: x }]`,
		"duplicate address":           `[{ mac: "52:54:00:00:00:01", address: 10.0.0.1/24 }, { mac: "52:54:00:00:00:02", address: 10.0.0.1/16 }]`,
		"unknown profile":             `[{ mac: "52:54:00:00:00:01", address: 10.0.0.1/24, profile: nope }]`,
	} {
		if _, err := New([]byte("type: static\nhosts: "+hosts), profiles); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
