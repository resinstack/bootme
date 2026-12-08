package config

import (
	"net/netip"
	"testing"
	"time"
)

const base = "interface: eth0\ndata_dir: /srv\nbackends: [{type: static}]\n"

func TestAuthoritative(t *testing.T) {
	c, err := Parse([]byte(base + "mode: authoritative"))
	if err != nil || c.DHCP == nil || c.DHCP.LeaseTime != 12*time.Hour || c.DHCP.ReplyDelay != 0 {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = Parse([]byte(base + `mode: authoritative
dhcp:
  lease_time: 1h
  reply_delay: 5s
  router: 10.0.0.1
  dns: [10.0.0.2, 10.0.0.3]
  domain: lab.example
  domain_search: [lab.example]
  ntp: [10.0.0.4]
`))
	if err != nil {
		t.Fatal(err)
	}
	d := c.DHCP
	if d.LeaseTime != time.Hour || d.ReplyDelay != 5*time.Second || d.Router != netip.MustParseAddr("10.0.0.1") ||
		len(d.DNS) != 2 || d.DNS[1] != netip.MustParseAddr("10.0.0.3") || len(d.NTP) != 1 || len(d.DomainSearch) != 1 {
		t.Errorf("got %+v", d)
	}
}

func TestRejected(t *testing.T) {
	for name, extra := range map[string]string{
		"unknown mode":   "mode: both",
		"dhcp in proxy":  "dhcp: {router: 10.0.0.1}",
		"short lease":    "mode: authoritative\ndhcp: {lease_time: 10s}",
		"negative delay": "mode: authoritative\ndhcp: {reply_delay: -1s}",
		"bad router":     "mode: authoritative\ndhcp: {router: gateway}",
		"IPv6 dns":       "mode: authoritative\ndhcp: {dns: ['fd00::1']}",
		"unknown key":    "mode: authoritative\ndhcp: {gateway: 10.0.0.1}",
	} {
		if _, err := Parse([]byte(base + extra)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
