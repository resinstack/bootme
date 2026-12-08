package dhcp

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

// maxPending bounds the replies being held, so that a flood of made up MACs
// cannot exhaust memory. Real clients dropped here retransmit.
const maxPending = 8192

type held struct {
	reply func() // answers the latest packet
	timer *time.Timer
}

// delayer holds back replies, as a secondary server does to let the primary go
// first. A client that picks a server says so by broadcast, which cancels the
// held reply.
type delayer struct {
	delay time.Duration
	log   *slog.Logger

	mu      sync.Mutex
	pending map[string]*held // by MAC
}

func newDelayer(delay time.Duration, log *slog.Logger) *delayer {
	return &delayer{delay: delay, log: log, pending: map[string]*held{}}
}

// run calls reply for m, now or after the delay, or never if the client turns
// out not to need us. reply is not called once ctx is done.
func (d *delayer) run(ctx context.Context, m *dhcpv4.DHCPv4, reply func()) {
	// Only requests from clients tell us anything.
	if d.delay <= 0 || m.OpCode != dhcpv4.OpcodeBootRequest {
		reply()
		return
	}
	mac := m.ClientHWAddr.String()
	switch m.MessageType() {
	case dhcpv4.MessageTypeDiscover, dhcpv4.MessageTypeInform:
	case dhcpv4.MessageTypeRequest:
		// A named server was chosen from the offers: if it is us, answer at
		// once, and if not the client is being looked after.
		if m.ServerIdentifier() != nil {
			d.cancel(mac)
			reply()
			return
		}
	default:
		reply() // never answered, only logged
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if h, ok := d.pending[mac]; ok {
		// A retransmission. Keeping the deadline means a client that retries
		// faster than the delay still gets an answer.
		h.reply = reply
		return
	}
	if len(d.pending) >= maxPending {
		d.log.Warn("too many delayed replies, dropping request", "mac", mac)
		return
	}
	h := &held{reply: reply}
	d.pending[mac] = h
	h.timer = time.AfterFunc(d.delay, func() {
		d.mu.Lock()
		current, send := d.pending[mac] == h, h.reply
		if current {
			delete(d.pending, mac)
		}
		d.mu.Unlock()
		if current && ctx.Err() == nil {
			send()
		}
	})
}

func (d *delayer) cancel(mac string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if h, ok := d.pending[mac]; ok {
		h.timer.Stop()
		delete(d.pending, mac)
	}
}
