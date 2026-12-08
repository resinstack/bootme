// Package dhcp answers netboot clients' DHCP requests.
package dhcp

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"

	"github.com/the-maldridge/bootme/plugin"
)

// errNotNetboot marks packets that are none of our business.
var errNotNetboot = errors.New("not a netboot request")

const pxeClient = "PXEClient"

var arches = map[iana.Arch]plugin.Arch{
	iana.INTEL_X86PC: plugin.ArchBIOS,
	iana.EFI_X86_64:  plugin.ArchEFIX8664,
	iana.EFI_BC:      plugin.ArchEFIX8664, // many x86_64 firmwares send this
	iana.EFI_ARM64:   plugin.ArchEFIARM64,
}

// Classify extracts what backends need from a client packet.
func Classify(m *dhcpv4.DHCPv4) (*plugin.Request, error) {
	if m.OpCode != dhcpv4.OpcodeBootRequest || !strings.HasPrefix(m.ClassIdentifier(), pxeClient) {
		return nil, errNotNetboot
	}
	types := m.ClientArch()
	if len(types) == 0 {
		return nil, errors.New("client sent no architecture (option 93)")
	}
	arch, ok := arches[types[0]]
	if !ok {
		return nil, fmt.Errorf("unsupported client architecture %d (%s)", uint16(types[0]), types[0])
	}
	r := &plugin.Request{
		MAC:         m.ClientHWAddr.String(),
		UUID:        uuid(m.Options.Get(dhcpv4.OptionClientMachineIdentifier)),
		Arch:        arch,
		VendorClass: m.ClassIdentifier(),
		Hostname:    m.HostName(),
		UserClasses: m.UserClass(),
	}
	r.IPXE = slices.Contains(r.UserClasses, "iPXE")
	if relayed(m) {
		r.RelayIP = m.GatewayIPAddr.String()
	}
	if rai := m.RelayAgentInfo(); rai != nil {
		r.CircuitID = rai.Get(dhcpv4.AgentCircuitIDSubOption)
		r.RemoteID = rai.Get(dhcpv4.AgentRemoteIDSubOption)
	}
	return r, nil
}

func relayed(m *dhcpv4.DHCPv4) bool {
	return m.GatewayIPAddr != nil && !m.GatewayIPAddr.IsUnspecified()
}

// uuid formats option 97 (a zero type byte and 16 bytes) in wire order.
func uuid(b []byte) string {
	if len(b) != 17 || b[0] != 0 {
		return ""
	}
	u := b[1:]
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}
