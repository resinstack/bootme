package dhcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/dhcpv4/server4"
)

// destination sends relayed replies to the relay, refusals to everyone and the
// rest back to the peer, which server4 has already set to broadcast for
// unaddressed clients.
func destination(m, reply *dhcpv4.DHCPv4, peer net.Addr) net.Addr {
	if relayed(m) {
		return &net.UDPAddr{IP: m.GatewayIPAddr, Port: dhcpv4.ServerPort}
	}
	// The client's address is what is being refused (RFC 2131 4.1).
	if reply.MessageType() == dhcpv4.MessageTypeNak {
		return &net.UDPAddr{IP: net.IPv4bcast, Port: dhcpv4.ClientPort}
	}
	return peer
}

func handler(ctx context.Context, r Responder, port int, delay *delayer, log *slog.Logger) server4.Handler {
	return func(conn net.PacketConn, peer net.Addr, m *dhcpv4.DHCPv4) {
		delay.run(ctx, m, func() {
			reply, err := r.Respond(ctx, m, port)
			if err != nil {
				log.Warn("not replying", "error", err)
				return
			}
			if reply == nil {
				return
			}
			if _, err := conn.WriteTo(reply.ToBytes(), destination(m, reply, peer)); err != nil {
				log.Error("send reply", "mac", m.ClientHWAddr, "error", err)
			}
		})
	}
}

// Serve listens on the Responder's ports of iface until ctx is done. A delay
// holds back replies so that another server can answer first.
func Serve(ctx context.Context, iface string, r Responder, delay time.Duration, log *slog.Logger) error {
	delayed := newDelayer(delay, log)
	var servers []*server4.Server
	closeAll := func() {
		for _, s := range servers {
			_ = s.Close()
		}
	}
	for _, port := range r.Ports() {
		s, err := server4.NewServer(iface, &net.UDPAddr{IP: net.IPv4zero, Port: port}, handler(ctx, r, port, delayed, log))
		if err != nil {
			closeAll()
			return fmt.Errorf("dhcp port %d: %w", port, err)
		}
		servers = append(servers, s)
	}

	errs := make(chan error, len(servers))
	for _, s := range servers {
		go func() { errs <- s.Serve() }()
	}
	var err error
	select {
	case <-ctx.Done():
	case err = <-errs:
		err = fmt.Errorf("dhcp: %w", err)
	}
	closeAll()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}
