package dhcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"

	"github.com/insomniacslk/dhcp/dhcpv4"

	"github.com/the-maldridge/bootme/plugin"
)

// Ports the server listens on.
const (
	ServerPort = 67
	PXEPort    = 4011
)

// maxBootFile is the BOOTP file field less its terminator.
const maxBootFile = 127

// Responder decides the reply to a packet received on port. A nil reply and nil
// error means stay silent.
type Responder interface {
	// Ports are the ones to listen on.
	Ports() []int
	Respond(ctx context.Context, m *dhcpv4.DHCPv4, port int) (*dhcpv4.DHCPv4, error)
}

// BootFiler chooses the boot file for a client.
type BootFiler interface {
	BootFile(ctx context.Context, r *plugin.Request) (string, error)
}

// Proxy sends boot information only, leaving addresses to another server.
type Proxy struct {
	IP   netip.Addr // ours, advertised as server and next server
	Boot BootFiler
	Log  *slog.Logger
}

// Ports implements Responder.
func (p *Proxy) Ports() []int { return []int{ServerPort, PXEPort} }

// Respond implements Responder.
func (p *Proxy) Respond(ctx context.Context, m *dhcpv4.DHCPv4, port int) (*dhcpv4.DHCPv4, error) {
	var replyType dhcpv4.MessageType
	switch {
	case port == ServerPort && m.MessageType() == dhcpv4.MessageTypeDiscover:
		replyType = dhcpv4.MessageTypeOffer
	case port == PXEPort && m.MessageType() == dhcpv4.MessageTypeRequest:
		replyType = dhcpv4.MessageTypeAck
	default:
		// REQUESTs on port 67 belong to the server leasing the address.
		return nil, nil
	}

	r, err := Classify(m)
	if errors.Is(err, errNotNetboot) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", m.ClientHWAddr, err)
	}
	log := p.Log.With("mac", r.MAC, "arch", r.Arch, "ipxe", r.IPXE)

	file, err := p.Boot.BootFile(ctx, r)
	if errors.Is(err, plugin.ErrNoMatch) {
		log.Debug("no backend match, staying silent", "uuid", r.UUID)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.MAC, err)
	}
	if len(file) > maxBootFile {
		return nil, fmt.Errorf("%s: boot file name is %d bytes, limit %d: %q", r.MAC, len(file), maxBootFile, file)
	}

	ip := net.IP(p.IP.AsSlice())
	// Suboption 6 (discovery control) = 8: use the boot file in this reply
	// without looking for boot servers. 255 ends the list.
	vendor := []byte{6, 1, 8, 255}
	mods := []dhcpv4.Modifier{
		dhcpv4.WithMessageType(replyType),
		dhcpv4.WithServerIP(ip),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(ip)),
		dhcpv4.WithOption(dhcpv4.OptClassIdentifier(pxeClient)),
		dhcpv4.WithOption(dhcpv4.OptTFTPServerName(p.IP.String())),
		dhcpv4.WithOption(dhcpv4.OptBootFileName(file)),
		dhcpv4.WithGeneric(dhcpv4.OptionVendorSpecificInformation, vendor),
		dhcpv4.WithOptionCopied(m, dhcpv4.OptionClientMachineIdentifier),
	}
	if replyType == dhcpv4.MessageTypeAck {
		mods = append(mods, dhcpv4.WithClientIP(m.ClientIPAddr))
	}
	reply, err := dhcpv4.NewReplyFromRequest(m, mods...)
	if err != nil {
		return nil, fmt.Errorf("%s: build reply: %w", r.MAC, err)
	}
	reply.ServerHostName = p.IP.String()
	reply.BootFileName = file
	log.Info("offering boot file", "type", replyType, "file", file, "uuid", r.UUID)
	return reply, nil
}
