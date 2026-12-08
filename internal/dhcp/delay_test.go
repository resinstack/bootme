package dhcp

import (
	"context"
	"io"
	"log/slog"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

const delay = 5 * time.Second

type sent struct {
	name string
	at   time.Duration
}

// delayed runs script against a delayer and returns what was answered when.
func delayed(t *testing.T, wait time.Duration, script func(send func(string, *dhcpv4.DHCPv4))) []sent {
	var (
		mu  sync.Mutex
		got []sent
	)
	synctest.Test(t, func(t *testing.T) {
		d := newDelayer(wait, slog.New(slog.NewTextHandler(io.Discard, nil)))
		start := time.Now()
		script(func(name string, m *dhcpv4.DHCPv4) {
			d.run(context.Background(), m, func() {
				mu.Lock()
				defer mu.Unlock()
				got = append(got, sent{name, time.Since(start)})
			})
		})
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(d.pending) != 0 {
			t.Errorf("%d replies left pending", len(d.pending))
		}
	})
	return got
}

func TestDelay(t *testing.T) {
	discover := plain(t, dhcpv4.MessageTypeDiscover)
	for name, tc := range map[string]struct {
		wait   time.Duration
		script func(send func(string, *dhcpv4.DHCPv4))
		want   []sent
	}{
		"no delay": {0, func(send func(string, *dhcpv4.DHCPv4)) {
			send("discover", discover)
		}, []sent{{"discover", 0}}},
		"held": {delay, func(send func(string, *dhcpv4.DHCPv4)) {
			send("discover", discover)
		}, []sent{{"discover", delay}}},
		"retransmission keeps the deadline": {delay, func(send func(string, *dhcpv4.DHCPv4)) {
			send("first", discover)
			time.Sleep(4 * time.Second)
			send("second", discover)
		}, []sent{{"second", delay}}},
		"client picks the other server": {delay, func(send func(string, *dhcpv4.DHCPv4)) {
			send("discover", discover)
			time.Sleep(time.Second)
			send("request", plain(t, dhcpv4.MessageTypeRequest, serverID(them), requested(leased)))
			// Respond is silent for another server's request.
		}, []sent{{"request", time.Second}}},
		"client picks us": {delay, func(send func(string, *dhcpv4.DHCPv4)) {
			send("request", plain(t, dhcpv4.MessageTypeRequest, serverID(us), requested(leased)))
		}, []sent{{"request", 0}}},
		"reboot is held": {delay, func(send func(string, *dhcpv4.DHCPv4)) {
			send("request", plain(t, dhcpv4.MessageTypeRequest, requested(leased)))
		}, []sent{{"request", delay}}},
		"clients are separate": {delay, func(send func(string, *dhcpv4.DHCPv4)) {
			send("one", discover)
			send("two", plain(t, dhcpv4.MessageTypeDiscover, dhcpv4.WithHwAddr(net.HardwareAddr{2, 0, 0, 0, 0, 2})))
			send("request", plain(t, dhcpv4.MessageTypeRequest, serverID(them)))
		}, []sent{{"request", 0}, {"two", delay}}},
	} {
		if got := delayed(t, tc.wait, tc.script); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
