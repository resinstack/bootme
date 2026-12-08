package dhcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"
	"github.com/insomniacslk/dhcp/rfc1035label"

	"github.com/the-maldridge/bootme/plugin"
)

// Decider says what a client's address is and what it boots.
type Decider interface {
	Decide(ctx context.Context, r *plugin.Request) (plugin.Decision, error)
	BootFileFor(r *plugin.Request, d plugin.Decision) string
}

// Network is what every client on the subnet is told.
type Network struct {
	LeaseTime    time.Duration
	Router       netip.Addr // zero for none
	DNS          []netip.Addr
	Domain       string
	DomainSearch []string
	NTP          []netip.Addr
}

// Assignment is a checked lease with the network defaults filled in.
type Assignment struct {
	Address  netip.Prefix
	Hostname string
	Router   netip.Addr
	DNS      []netip.Addr
}

// Authoritative is the DHCP server for the subnet it sits on. It keeps no lease
// state: every address comes from the backend, so several servers with the same
// answers need not talk to each other.
//
// It says nothing about hosts it has no address for, and in particular never
// refuses them one, so that a broken backend cannot take addresses away.
type Authoritative struct {
	Prefix  netip.Prefix // our address and the subnet's length
	Network Network
	Boot    Decider
	Log     *slog.Logger
}

// Ports implements Responder.
func (a *Authoritative) Ports() []int { return []int{ServerPort} }

// Respond implements Responder.
func (a *Authoritative) Respond(ctx context.Context, m *dhcpv4.DHCPv4, _ int) (*dhcpv4.DHCPv4, error) {
	// BOOTP has no message type.
	if m.OpCode != dhcpv4.OpcodeBootRequest || m.MessageType() == dhcpv4.MessageTypeNone {
		return nil, nil
	}
	if m.HWType != iana.HWTypeEthernet || len(m.ClientHWAddr) != 6 {
		a.Log.Debug("ignoring non-Ethernet client", "hwtype", m.HWType, "hwaddr", m.ClientHWAddr)
		return nil, nil
	}
	if relayed(m) {
		return nil, fmt.Errorf("%s: relayed by %s, which authoritative mode does not support", m.ClientHWAddr, m.GatewayIPAddr)
	}

	ip := a.Prefix.Addr()
	server := addr(m.ServerIdentifier())
	ours := !server.IsValid() || server == ip

	switch m.MessageType() {
	case dhcpv4.MessageTypeDiscover:
		return a.lease(ctx, m, netip.Addr{})
	case dhcpv4.MessageTypeRequest:
		if !ours {
			return nil, nil
		}
		// Selecting and rebooting clients send option 50, renewing and
		// rebinding ones their current address.
		want := addr(m.RequestedIPAddress())
		if !want.IsValid() {
			want = addr(m.ClientIPAddr)
		}
		if !want.IsValid() {
			return nil, nil
		}
		return a.lease(ctx, m, want)
	case dhcpv4.MessageTypeInform:
		return a.inform(m)
	case dhcpv4.MessageTypeDecline:
		if ours {
			a.Log.Error("client declined its address; something else is probably using it",
				"mac", m.ClientHWAddr, "address", m.RequestedIPAddress())
		}
	case dhcpv4.MessageTypeRelease:
		if ours {
			a.Log.Info("client released its address", "mac", m.ClientHWAddr, "address", m.ClientIPAddr)
		}
	}
	return nil, nil
}

// addr converts an address from a packet. Absent and 0.0.0.0 are invalid.
func addr(ip net.IP) netip.Addr {
	a, ok := netip.AddrFromSlice(ip.To4())
	if !ok || a.IsUnspecified() {
		return netip.Addr{}
	}
	return a
}

// lease answers a DISCOVER, or a REQUEST for want.
func (a *Authoritative) lease(ctx context.Context, m *dhcpv4.DHCPv4, want netip.Addr) (*dhcpv4.DHCPv4, error) {
	r := identify(m)
	arch, err := netbootArch(m)
	if err != nil && !errors.Is(err, errNotNetboot) {
		a.Log.Warn("cannot netboot client, giving it an address only", "mac", r.MAC, "error", err)
	}
	r.Arch = arch
	log := a.Log.With("mac", r.MAC)

	d, err := a.Boot.Decide(ctx, r)
	if errors.Is(err, plugin.ErrNoMatch) {
		log.Debug("no backend match, staying silent", "uuid", r.UUID)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.MAC, err)
	}
	if d.Lease == nil {
		log.Debug("backend gave no address, staying silent", "uuid", r.UUID)
		return nil, nil
	}
	as, err := a.Assign(d.Lease)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.MAC, err)
	}

	replyType := dhcpv4.MessageTypeOffer
	if m.MessageType() == dhcpv4.MessageTypeRequest {
		replyType = dhcpv4.MessageTypeAck
		if want != as.Address.Addr() {
			log.Info("refusing address", "requested", want, "address", as.Address.Addr())
			return a.nak(m)
		}
	}

	t := a.Network.LeaseTime
	mods := a.options(as)
	mods = append(mods,
		dhcpv4.WithMessageType(replyType),
		dhcpv4.WithYourIP(as.Address.Addr().AsSlice()),
		dhcpv4.WithOption(dhcpv4.OptIPAddressLeaseTime(t)),
		dhcpv4.WithOption(dhcpv4.OptRenewTimeValue(t/2)),
		dhcpv4.WithOption(dhcpv4.OptRebindingTimeValue(t*7/8)),
	)
	if as.Hostname != "" {
		mods = append(mods, dhcpv4.WithOption(dhcpv4.OptHostName(as.Hostname)))
	}
	if replyType == dhcpv4.MessageTypeAck {
		mods = append(mods, dhcpv4.WithClientIP(m.ClientIPAddr))
	}

	var file string
	if r.Arch != "" {
		file = a.Boot.BootFileFor(r, d)
	}
	if len(file) > maxBootFile {
		return nil, fmt.Errorf("%s: boot file name is %d bytes, limit %d: %q", r.MAC, len(file), maxBootFile, file)
	}
	if file != "" {
		// No option 60 or 43: those would make PXE firmware treat us as a
		// proxy and look for a boot server on port 4011.
		ip := a.Prefix.Addr()
		mods = append(mods,
			dhcpv4.WithServerIP(ip.AsSlice()),
			dhcpv4.WithOption(dhcpv4.OptTFTPServerName(ip.String())),
			dhcpv4.WithOption(dhcpv4.OptBootFileName(file)),
			dhcpv4.WithOptionCopied(m, dhcpv4.OptionClientMachineIdentifier),
		)
	}

	reply, err := dhcpv4.NewReplyFromRequest(m, mods...)
	if err != nil {
		return nil, fmt.Errorf("%s: build reply: %w", r.MAC, err)
	}
	if file != "" {
		reply.ServerHostName = a.Prefix.Addr().String()
		reply.BootFileName = file
	}
	log.Info("leasing address", "type", replyType, "address", as.Address.Addr(), "arch", r.Arch, "file", file)
	return reply, nil
}

// Assign checks a backend's lease and fills in the network defaults.
func (a *Authoritative) Assign(l *plugin.Lease) (Assignment, error) {
	as := Assignment{Hostname: l.Hostname, Router: a.Network.Router, DNS: a.Network.DNS}
	p, err := netip.ParsePrefix(l.Address)
	if err != nil || !p.Addr().Is4() {
		return as, fmt.Errorf("lease address %q is not IPv4 CIDR", l.Address)
	}
	as.Address = p
	subnet := a.Prefix.Masked()
	if p.Masked() != subnet {
		return as, fmt.Errorf("lease address %s is not in our subnet %s", p, subnet)
	}
	if l.Router != "" {
		as.Router, err = netip.ParseAddr(l.Router)
		if err != nil || !subnet.Contains(as.Router) {
			return as, fmt.Errorf("lease router %q is not an address in %s", l.Router, subnet)
		}
	}
	if len(l.DNS) > 0 {
		as.DNS = nil
		for _, s := range l.DNS {
			d, err := netip.ParseAddr(s)
			if err != nil || !d.Is4() {
				return as, fmt.Errorf("lease dns %q is not an IPv4 address", s)
			}
			as.DNS = append(as.DNS, d)
		}
	}
	switch p.Addr() {
	case subnet.Addr(), broadcast(subnet):
		return as, fmt.Errorf("lease address %s is the network or broadcast address", p)
	case a.Prefix.Addr():
		return as, fmt.Errorf("lease address %s is our own", p)
	case as.Router:
		return as, fmt.Errorf("lease address %s is the router's", p)
	}
	return as, nil
}

func broadcast(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().As4()
	mask := net.CIDRMask(p.Bits(), 32)
	for i := range b {
		b[i] |= ^mask[i]
	}
	return netip.AddrFrom4(b)
}

func ips(addrs []netip.Addr) []net.IP {
	out := make([]net.IP, len(addrs))
	for i, a := range addrs {
		out[i] = a.AsSlice()
	}
	return out
}

// options are the subnet settings, plus our identity.
func (a *Authoritative) options(as Assignment) []dhcpv4.Modifier {
	n := a.Network
	opts := []dhcpv4.Option{
		dhcpv4.OptServerIdentifier(a.Prefix.Addr().AsSlice()),
		dhcpv4.OptSubnetMask(net.CIDRMask(a.Prefix.Bits(), 32)),
		dhcpv4.OptBroadcastAddress(broadcast(a.Prefix).AsSlice()),
	}
	if as.Router.IsValid() {
		opts = append(opts, dhcpv4.OptRouter(as.Router.AsSlice()))
	}
	if len(as.DNS) > 0 {
		opts = append(opts, dhcpv4.OptDNS(ips(as.DNS)...))
	}
	if n.Domain != "" {
		opts = append(opts, dhcpv4.OptDomainName(n.Domain))
	}
	if len(n.DomainSearch) > 0 {
		opts = append(opts, dhcpv4.OptDomainSearch(&rfc1035label.Labels{Labels: slices.Clone(n.DomainSearch)}))
	}
	if len(n.NTP) > 0 {
		opts = append(opts, dhcpv4.OptNTPServers(ips(n.NTP)...))
	}
	mods := make([]dhcpv4.Modifier, len(opts))
	for i, o := range opts {
		mods[i] = dhcpv4.WithOption(o)
	}
	return mods
}

// inform answers a client that already has an address and wants settings.
func (a *Authoritative) inform(m *dhcpv4.DHCPv4) (*dhcpv4.DHCPv4, error) {
	client := addr(m.ClientIPAddr)
	if !client.IsValid() || !a.Prefix.Contains(client) {
		return nil, nil
	}
	mods := a.options(Assignment{Router: a.Network.Router, DNS: a.Network.DNS})
	mods = append(mods, dhcpv4.WithMessageType(dhcpv4.MessageTypeAck), dhcpv4.WithClientIP(m.ClientIPAddr))
	reply, err := dhcpv4.NewReplyFromRequest(m, mods...)
	if err != nil {
		return nil, fmt.Errorf("%s: build reply: %w", m.ClientHWAddr, err)
	}
	return reply, nil
}

func (a *Authoritative) nak(m *dhcpv4.DHCPv4) (*dhcpv4.DHCPv4, error) {
	reply, err := dhcpv4.NewReplyFromRequest(m,
		dhcpv4.WithMessageType(dhcpv4.MessageTypeNak),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(a.Prefix.Addr().AsSlice())),
		dhcpv4.WithOption(dhcpv4.OptMessage("wrong address")),
	)
	if err != nil {
		return nil, fmt.Errorf("%s: build reply: %w", m.ClientHWAddr, err)
	}
	return reply, nil
}
