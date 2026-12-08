package dhcp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/iana"

	"github.com/the-maldridge/bootme/plugin"
)

type fakeBoot struct {
	file string
	err  error
	got  *plugin.Request
}

func (f *fakeBoot) BootFile(_ context.Context, r *plugin.Request) (string, error) {
	f.got = r
	return f.file, f.err
}

var mac = net.HardwareAddr{0x52, 0x54, 0x00, 0x12, 0x34, 0x56}

var guid = []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

func packet(t *testing.T, typ dhcpv4.MessageType, arch iana.Arch, mods ...dhcpv4.Modifier) *dhcpv4.DHCPv4 {
	t.Helper()
	base := []dhcpv4.Modifier{
		dhcpv4.WithHwAddr(mac),
		dhcpv4.WithMessageType(typ),
		dhcpv4.WithOption(dhcpv4.OptClassIdentifier("PXEClient:Arch:00007:UNDI:003016")),
		dhcpv4.WithOption(dhcpv4.OptClientArch(arch)),
		dhcpv4.WithGeneric(dhcpv4.OptionClientMachineIdentifier, guid),
	}
	m, err := dhcpv4.New(append(base, mods...)...)
	if err != nil {
		t.Fatal(err)
	}
	// Round trip so tests see what the wire would give.
	m, err = dhcpv4.FromBytes(m.ToBytes())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func proxy(b BootFiler) *Proxy {
	return &Proxy{IP: netip.MustParseAddr("10.0.0.5"), Boot: b, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		wire iana.Arch
		want plugin.Arch
	}{
		{iana.INTEL_X86PC, plugin.ArchBIOS},
		{iana.EFI_X86_64, plugin.ArchEFIX8664},
		{iana.EFI_BC, plugin.ArchEFIX8664},
		{iana.EFI_ARM64, plugin.ArchEFIARM64},
	} {
		r, err := Classify(packet(t, dhcpv4.MessageTypeDiscover, tc.wire))
		if err != nil {
			t.Fatalf("%v: %v", tc.wire, err)
		}
		if r.Arch != tc.want || r.IPXE || r.MAC != "52:54:00:12:34:56" || r.UUID != "01020304-0506-0708-090a-0b0c0d0e0f10" {
			t.Errorf("%v: got %+v", tc.wire, r)
		}
	}
	if _, err := Classify(packet(t, dhcpv4.MessageTypeDiscover, iana.EFI_IA32)); err == nil {
		t.Error("IA32 should be rejected")
	}
}

func TestClassifyIPXEAndRelay(t *testing.T) {
	m := packet(t, dhcpv4.MessageTypeDiscover, iana.EFI_X86_64,
		// iPXE sends a bare string, not RFC 3004 encoding.
		dhcpv4.WithGeneric(dhcpv4.OptionUserClassInformation, []byte("iPXE")),
		dhcpv4.WithGatewayIP(net.IPv4(10, 1, 0, 1)),
		dhcpv4.WithOption(dhcpv4.OptRelayAgentInfo(
			dhcpv4.OptGeneric(dhcpv4.AgentCircuitIDSubOption, []byte("port7")))),
	)
	r, err := Classify(m)
	if err != nil {
		t.Fatal(err)
	}
	if !r.IPXE || r.RelayIP != "10.1.0.1" || string(r.CircuitID) != "port7" {
		t.Errorf("got %+v", r)
	}
	dst := destination(m, &dhcpv4.DHCPv4{}, &net.UDPAddr{IP: net.IPv4bcast, Port: 68}).(*net.UDPAddr)
	if !dst.IP.Equal(net.IPv4(10, 1, 0, 1)) || dst.Port != 67 {
		t.Errorf("relayed destination = %v", dst)
	}
}

func TestOffer(t *testing.T) {
	req := packet(t, dhcpv4.MessageTypeDiscover, iana.EFI_X86_64)
	reply, err := proxy(&fakeBoot{file: "ipxe.efi"}).Respond(context.Background(), req, ServerPort)
	if err != nil {
		t.Fatal(err)
	}
	reply, err = dhcpv4.FromBytes(reply.ToBytes())
	if err != nil {
		t.Fatal(err)
	}
	ip := net.IPv4(10, 0, 0, 5)
	if reply.OpCode != dhcpv4.OpcodeBootReply || reply.MessageType() != dhcpv4.MessageTypeOffer {
		t.Errorf("type: %v %v", reply.OpCode, reply.MessageType())
	}
	if reply.TransactionID != req.TransactionID || !bytes.Equal(reply.ClientHWAddr, mac) {
		t.Error("transaction or hardware address not echoed")
	}
	if !reply.YourIPAddr.IsUnspecified() {
		t.Errorf("proxy must not assign an address, got %v", reply.YourIPAddr)
	}
	if !reply.ServerIPAddr.Equal(ip) || !reply.ServerIdentifier().Equal(ip) || reply.TFTPServerName() != "10.0.0.5" {
		t.Error("server address wrong")
	}
	if reply.BootFileName != "ipxe.efi" || reply.BootFileNameOption() != "ipxe.efi" {
		t.Error("boot file wrong")
	}
	if reply.ClassIdentifier() != "PXEClient" {
		t.Errorf("class = %q", reply.ClassIdentifier())
	}
	if !bytes.Equal(reply.Options.Get(dhcpv4.OptionClientMachineIdentifier), guid) {
		t.Error("option 97 not echoed")
	}
	if got := reply.Options.Get(dhcpv4.OptionVendorSpecificInformation); !bytes.Equal(got, []byte{6, 1, 8, 255}) {
		t.Errorf("option 43 = %v", got)
	}
}

func TestAckOnPXEPort(t *testing.T) {
	req := packet(t, dhcpv4.MessageTypeRequest, iana.EFI_ARM64, dhcpv4.WithClientIP(net.IPv4(10, 0, 0, 99)))
	reply, err := proxy(&fakeBoot{file: "x"}).Respond(context.Background(), req, PXEPort)
	if err != nil {
		t.Fatal(err)
	}
	if reply.MessageType() != dhcpv4.MessageTypeAck || !reply.ClientIPAddr.Equal(net.IPv4(10, 0, 0, 99)) {
		t.Errorf("got %s", reply.Summary())
	}
}

func TestSilence(t *testing.T) {
	boot := &fakeBoot{file: "x"}
	notPXE, _ := dhcpv4.NewDiscovery(mac)
	for name, tc := range map[string]struct {
		m    *dhcpv4.DHCPv4
		port int
		boot BootFiler
		err  bool
	}{
		"request on 67":    {packet(t, dhcpv4.MessageTypeRequest, iana.EFI_X86_64), ServerPort, boot, false},
		"discover on 4011": {packet(t, dhcpv4.MessageTypeDiscover, iana.EFI_X86_64), PXEPort, boot, false},
		"not PXE":          {notPXE, ServerPort, boot, false},
		"no match":         {packet(t, dhcpv4.MessageTypeDiscover, iana.EFI_X86_64), ServerPort, &fakeBoot{err: plugin.ErrNoMatch}, false},
		"backend error":    {packet(t, dhcpv4.MessageTypeDiscover, iana.EFI_X86_64), ServerPort, &fakeBoot{err: errors.New("down")}, true},
		"name too long":    {packet(t, dhcpv4.MessageTypeDiscover, iana.EFI_X86_64), ServerPort, &fakeBoot{file: strings.Repeat("a", 128)}, true},
	} {
		reply, err := proxy(tc.boot).Respond(context.Background(), tc.m, tc.port)
		if reply != nil || (err != nil) != tc.err {
			t.Errorf("%s: reply=%v err=%v", name, reply != nil, err)
		}
	}
}
