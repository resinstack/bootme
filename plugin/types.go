// Package plugin defines the contract between bootme and its backends, and
// implements the plugin side of the exec plugin protocol.
package plugin

import (
	"context"
	"errors"
	"fmt"
)

// Arch is the client firmware architecture.
type Arch string

// Architectures bootme can netboot.
const (
	ArchBIOS     Arch = "bios"
	ArchEFIX8664 Arch = "efi-x86_64"
	ArchEFIARM64 Arch = "efi-arm64"
)

// Arches lists every supported architecture.
var Arches = []Arch{ArchBIOS, ArchEFIX8664, ArchEFIARM64}

// Valid reports whether a is a supported architecture.
func (a Arch) Valid() bool {
	return a == ArchBIOS || a == ArchEFIX8664 || a == ArchEFIARM64
}

// Request describes a netbooting client, taken from its DHCP packet.
type Request struct {
	MAC         string   `json:"mac"`
	UUID        string   `json:"uuid,omitempty"`
	Arch        Arch     `json:"arch"`
	VendorClass string   `json:"vendor_class,omitempty"`
	Hostname    string   `json:"hostname,omitempty"`
	RelayIP     string   `json:"relay_ip,omitempty"`
	UserClasses []string `json:"user_classes,omitempty"`
	// IPXE is true when the client is already running iPXE.
	IPXE      bool   `json:"ipxe"`
	CircuitID []byte `json:"circuit_id,omitempty"`
	RemoteID  []byte `json:"remote_id,omitempty"`
}

// Decision says what a host should boot. Exactly one of Profile, Kernel, Script
// and BootFile must be set.
//
// A backend should return the same Decision whether or not Request.IPXE is
// set: bootme takes care of loading iPXE first.
type Decision struct {
	// Profile names one of the profiles in bootme's configuration, which
	// supplies everything else.
	Profile string `json:"profile,omitempty"`
	// Kernel and Initrd are full URLs or paths inside the data directory.
	Kernel string   `json:"kernel,omitempty"`
	Initrd []string `json:"initrd,omitempty"`
	// Cmdline and Script are templates with .HTTPBase, .MAC and .Arch.
	Cmdline string `json:"cmdline,omitempty"`
	// Script is a complete iPXE script.
	Script string `json:"script,omitempty"`
	// BootFile is offered to the client as is, skipping iPXE.
	BootFile string `json:"bootfile,omitempty"`
	// Lease is reserved for running as the only DHCP server. It is ignored
	// in proxy mode.
	Lease *Lease `json:"lease,omitempty"`
}

// Lease is address configuration for a client.
type Lease struct {
	Address string   `json:"address"` // CIDR, e.g. 10.0.0.10/24
	Router  string   `json:"router,omitempty"`
	DNS     []string `json:"dns,omitempty"`
}

// Validate reports whether the Decision is coherent.
func (d Decision) Validate() error {
	n := 0
	for _, s := range []string{d.Profile, d.Kernel, d.Script, d.BootFile} {
		if s != "" {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("exactly one of profile, kernel, script and bootfile must be set, got %d", n)
	}
	if d.Kernel == "" && (len(d.Initrd) > 0 || d.Cmdline != "") {
		return errors.New("initrd and cmdline require kernel")
	}
	return nil
}

// ErrNoMatch means the backend has nothing to say about a host. bootme moves
// on to the next backend. Any other error stops the lookup and the host gets no
// reply.
var ErrNoMatch = errors.New("no match")

// Backend decides what hosts boot. Lookup may be called concurrently.
type Backend interface {
	Lookup(ctx context.Context, r *Request) (Decision, error)
}
