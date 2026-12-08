package dhcp

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"

	"github.com/the-maldridge/bootme/plugin"
)

type fakeDecider struct {
	d    plugin.Decision
	err  error
	file string
	got  *plugin.Request
}

func (f *fakeDecider) Decide(_ context.Context, r *plugin.Request) (plugin.Decision, error) {
	f.got = r
	return f.d, f.err
}

func (f *fakeDecider) BootFileFor(*plugin.Request, plugin.Decision) string { return f.file }

var (
	us     = net.IPv4(10, 0, 0, 5)
	them   = net.IPv4(10, 0, 0, 6)
	leased = net.IPv4(10, 0, 0, 10)
	other  = net.IPv4(10, 0, 0, 11)
)

func leaseFor(address string) *fakeDecider {
	return &fakeDecider{d: plugin.Decision{Lease: &plugin.Lease{Address: address, Hostname: "n1"}}, file: "ipxe.efi"}
}

func authoritative(b Decider) *Authoritative {
	return &Authoritative{
		Prefix: netip.MustParsePrefix("10.0.0.5/24"),
		Network: Network{
			LeaseTime:    8 * time.Hour,
			Router:       netip.MustParseAddr("10.0.0.1"),
			DNS:          []netip.Addr{netip.MustParseAddr("10.0.0.2")},
			Domain:       "lab.example",
			DomainSearch: []string{"lab.example", "example"},
			NTP:          []netip.Addr{netip.MustParseAddr("10.0.0.3")},
		},
		Boot: b,
		Log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// plain is a packet from a client that is not netbooting.
func plain(t *testing.T, typ dhcpv4.MessageType, mods ...dhcpv4.Modifier) *dhcpv4.DHCPv4 {
	t.Helper()
	base := []dhcpv4.Modifier{dhcpv4.WithHwAddr(mac), dhcpv4.WithMessageType(typ)}
	m, err := dhcpv4.New(append(base, mods...)...)
	if err != nil {
		t.Fatal(err)
	}
	m, err = dhcpv4.FromBytes(m.ToBytes())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func requested(ip net.IP) dhcpv4.Modifier {
	return dhcpv4.WithOption(dhcpv4.OptRequestedIPAddress(ip))
}

func serverID(ip net.IP) dhcpv4.Modifier {
	return dhcpv4.WithOption(dhcpv4.OptServerIdentifier(ip))
}

// respond returns the reply as the client would parse it.
func respond(t *testing.T, b Decider, m *dhcpv4.DHCPv4) (*dhcpv4.DHCPv4, error) {
	t.Helper()
	reply, err := authoritative(b).Respond(context.Background(), m, ServerPort)
	if reply == nil {
		return nil, err
	}
	reply, perr := dhcpv4.FromBytes(reply.ToBytes())
	if perr != nil {
		t.Fatal(perr)
	}
	return reply, err
}

func TestLeaseOffer(t *testing.T) {
	clientID := []byte{0xff, 1, 2, 3}
	req := plain(t, dhcpv4.MessageTypeDiscover, dhcpv4.WithGeneric(dhcpv4.OptionClientIdentifier, clientID))
	b := leaseFor("10.0.0.10/24")
	reply, err := respond(t, b, req)
	if err != nil || reply == nil {
		t.Fatal(reply, err)
	}
	if b.got.Arch != "" || b.got.MAC != "52:54:00:12:34:56" {
		t.Errorf("request = %+v", b.got)
	}
	if reply.MessageType() != dhcpv4.MessageTypeOffer || !reply.YourIPAddr.Equal(leased) || !reply.ServerIdentifier().Equal(us) {
		t.Errorf("got %s", reply.Summary())
	}
	if reply.IPAddressLeaseTime(0) != 8*time.Hour || reply.IPAddressRenewalTime(0) != 4*time.Hour || reply.IPAddressRebindingTime(0) != 7*time.Hour {
		t.Errorf("times: %s", reply.Summary())
	}
	if reply.SubnetMask().String() != "ffffff00" || !reply.BroadcastAddress().Equal(net.IPv4(10, 0, 0, 255)) {
		t.Errorf("subnet: %s", reply.Summary())
	}
	if len(reply.Router()) != 1 || !reply.Router()[0].Equal(net.IPv4(10, 0, 0, 1)) ||
		len(reply.DNS()) != 1 || !reply.DNS()[0].Equal(net.IPv4(10, 0, 0, 2)) ||
		len(reply.NTPServers()) != 1 || reply.DomainName() != "lab.example" || reply.HostName() != "n1" ||
		len(reply.DomainSearch().Labels) != 2 {
		t.Errorf("settings: %s", reply.Summary())
	}
	if string(reply.Options.Get(dhcpv4.OptionClientIdentifier)) != string(clientID) {
		t.Error("client identifier not echoed")
	}
	// Not netbooting, so nothing about booting.
	if !reply.ServerIPAddr.IsUnspecified() || reply.BootFileName != "" || reply.BootFileNameOption() != "" {
		t.Errorf("boot information sent: %s", reply.Summary())
	}
}

func TestLeaseNetboot(t *testing.T) {
	req := packet(t, dhcpv4.MessageTypeDiscover, iana.EFI_X86_64)
	b := leaseFor("10.0.0.10/24")
	reply, err := respond(t, b, req)
	if err != nil || reply == nil {
		t.Fatal(reply, err)
	}
	if b.got.Arch != plugin.ArchEFIX8664 || !reply.YourIPAddr.Equal(leased) {
		t.Errorf("arch %q, %s", b.got.Arch, reply.Summary())
	}
	if !reply.ServerIPAddr.Equal(us) || reply.BootFileName != "ipxe.efi" || reply.BootFileNameOption() != "ipxe.efi" || reply.TFTPServerName() != "10.0.0.5" {
		t.Errorf("boot information: %s", reply.Summary())
	}
	if reply.Options.Has(dhcpv4.OptionClassIdentifier) || reply.Options.Has(dhcpv4.OptionVendorSpecificInformation) {
		t.Error("looks like proxyDHCP")
	}

	// Unsupported firmware still gets its address.
	b = leaseFor("10.0.0.10/24")
	reply, err = respond(t, b, packet(t, dhcpv4.MessageTypeDiscover, iana.EFI_IA32))
	if err != nil || reply == nil || b.got.Arch != "" || reply.BootFileName != "" {
		t.Errorf("IA32: %v %v", reply, err)
	}
}

func TestLeaseOverrides(t *testing.T) {
	b := &fakeDecider{d: plugin.Decision{Lease: &plugin.Lease{Address: "10.0.0.10/24", Router: "10.0.0.254", DNS: []string{"192.0.2.1"}}}}
	reply, err := respond(t, b, plain(t, dhcpv4.MessageTypeDiscover))
	if err != nil || reply == nil {
		t.Fatal(reply, err)
	}
	if !reply.Router()[0].Equal(net.IPv4(10, 0, 0, 254)) || !reply.DNS()[0].Equal(net.IPv4(192, 0, 2, 1)) {
		t.Errorf("got %s", reply.Summary())
	}
}

func TestRequest(t *testing.T) {
	const ack, nak, silent = dhcpv4.MessageTypeAck, dhcpv4.MessageTypeNak, dhcpv4.MessageTypeNone
	for name, tc := range map[string]struct {
		mods []dhcpv4.Modifier
		want dhcpv4.MessageType
	}{
		"selecting us":             {[]dhcpv4.Modifier{serverID(us), requested(leased)}, ack},
		"selecting us, wrong":      {[]dhcpv4.Modifier{serverID(us), requested(other)}, nak},
		"selecting another server": {[]dhcpv4.Modifier{serverID(them), requested(leased)}, silent},
		"rebooting":                {[]dhcpv4.Modifier{requested(leased)}, ack},
		"rebooting, moved":         {[]dhcpv4.Modifier{requested(net.IPv4(192, 168, 1, 4))}, nak},
		"renewing":                 {[]dhcpv4.Modifier{dhcpv4.WithClientIP(leased)}, ack},
		"renewing, wrong":          {[]dhcpv4.Modifier{dhcpv4.WithClientIP(other)}, nak},
		"no address":               {nil, silent},
	} {
		reply, err := respond(t, leaseFor("10.0.0.10/24"), plain(t, dhcpv4.MessageTypeRequest, tc.mods...))
		got := silent
		if reply != nil {
			got = reply.MessageType()
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: %v %v, want %v", name, got, err, tc.want)
			continue
		}
		switch got {
		case nak:
			if !reply.YourIPAddr.IsUnspecified() || !reply.ServerIdentifier().Equal(us) || reply.Options.Has(dhcpv4.OptionIPAddressLeaseTime) {
				t.Errorf("%s: %s", name, reply.Summary())
			}
		case ack:
			if !reply.YourIPAddr.Equal(leased) {
				t.Errorf("%s: %s", name, reply.Summary())
			}
		}
	}
}

// Without an address of our own for a client we never refuse it one.
func TestAuthoritativeSilence(t *testing.T) {
	discover := plain(t, dhcpv4.MessageTypeDiscover)
	reboot := plain(t, dhcpv4.MessageTypeRequest, requested(other))
	bootp := plain(t, dhcpv4.MessageTypeDiscover)
	delete(bootp.Options, dhcpv4.OptionDHCPMessageType.Code())

	for name, tc := range map[string]struct {
		b   Decider
		err bool
	}{
		"no match":         {&fakeDecider{err: plugin.ErrNoMatch}, false},
		"backend error":    {&fakeDecider{err: errors.New("down")}, true},
		"no lease":         {&fakeDecider{d: plugin.Decision{Kernel: "k"}}, false},
		"bad address":      {leaseFor("10.0.0.10"), true},
		"other subnet":     {leaseFor("10.0.1.10/24"), true},
		"wrong mask":       {leaseFor("10.0.0.10/16"), true},
		"network address":  {leaseFor("10.0.0.0/24"), true},
		"broadcast":        {leaseFor("10.0.0.255/24"), true},
		"our address":      {leaseFor("10.0.0.5/24"), true},
		"router's address": {leaseFor("10.0.0.1/24"), true},
		"distant router":   {&fakeDecider{d: plugin.Decision{Lease: &plugin.Lease{Address: "10.0.0.10/24", Router: "10.9.9.9"}}}, true},
	} {
		for _, m := range []*dhcpv4.DHCPv4{discover, reboot} {
			reply, err := respond(t, tc.b, m)
			if reply != nil || (err != nil) != tc.err {
				t.Errorf("%s, %v: reply=%v err=%v", name, m.MessageType(), reply != nil, err)
			}
		}
	}

	for name, tc := range map[string]struct {
		m   *dhcpv4.DHCPv4
		err bool
	}{
		"BOOTP":   {bootp, false},
		"relayed": {plain(t, dhcpv4.MessageTypeDiscover, dhcpv4.WithGatewayIP(net.IPv4(10, 1, 0, 1))), true},
		"decline": {plain(t, dhcpv4.MessageTypeDecline, serverID(us), requested(leased)), false},
		"release": {plain(t, dhcpv4.MessageTypeRelease, serverID(us), dhcpv4.WithClientIP(leased)), false},
	} {
		reply, err := respond(t, leaseFor("10.0.0.10/24"), tc.m)
		if reply != nil || (err != nil) != tc.err {
			t.Errorf("%s: reply=%v err=%v", name, reply != nil, err)
		}
	}
}

func TestInform(t *testing.T) {
	b := &fakeDecider{err: errors.New("must not be asked")}
	reply, err := respond(t, b, plain(t, dhcpv4.MessageTypeInform, dhcpv4.WithClientIP(other)))
	if err != nil || reply == nil {
		t.Fatal(reply, err)
	}
	if b.got != nil || reply.MessageType() != dhcpv4.MessageTypeAck || !reply.YourIPAddr.IsUnspecified() ||
		reply.Options.Has(dhcpv4.OptionIPAddressLeaseTime) || reply.DomainName() != "lab.example" {
		t.Errorf("got %s", reply.Summary())
	}
}

func TestNakIsBroadcast(t *testing.T) {
	m := plain(t, dhcpv4.MessageTypeRequest, dhcpv4.WithClientIP(other))
	reply, err := respond(t, leaseFor("10.0.0.10/24"), m)
	if err != nil || reply == nil {
		t.Fatal(reply, err)
	}
	dst := destination(m, reply, &net.UDPAddr{IP: other, Port: 68}).(*net.UDPAddr)
	if !dst.IP.Equal(net.IPv4bcast) || dst.Port != 68 {
		t.Errorf("destination = %v", dst)
	}
}
