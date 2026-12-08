package backend_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/the-maldridge/bootme/internal/backend"
	"github.com/the-maldridge/bootme/internal/backend/httpapi"
	_ "github.com/the-maldridge/bootme/internal/backend/static"
	"github.com/the-maldridge/bootme/internal/config"
	"github.com/the-maldridge/bootme/internal/profile"
	"github.com/the-maldridge/bootme/plugin"
)

type fixed struct {
	d   plugin.Decision
	err error
}

func (f fixed) Lookup(context.Context, *plugin.Request) (plugin.Decision, error) { return f.d, f.err }

func TestChain(t *testing.T) {
	miss := fixed{err: plugin.ErrNoMatch}
	hit := fixed{d: plugin.Decision{Kernel: "k"}}
	broken := fixed{err: errors.New("inventory down")}
	invalid := fixed{d: plugin.Decision{}}

	for name, tc := range map[string]struct {
		chain   []plugin.Backend
		kernel  string
		noMatch bool
	}{
		"falls through":      {[]plugin.Backend{miss, hit}, "k", false},
		"nothing matches":    {[]plugin.Backend{miss, miss}, "", true},
		"error stops":        {[]plugin.Backend{broken, hit}, "", false},
		"invalid also stops": {[]plugin.Backend{invalid, hit}, "", false},
	} {
		c := &backend.Chain{}
		for _, b := range tc.chain {
			c.Add("x", b)
		}
		d, err := c.Lookup(context.Background(), &plugin.Request{Arch: plugin.ArchBIOS})
		if d.Kernel != tc.kernel || errors.Is(err, plugin.ErrNoMatch) != tc.noMatch || (err == nil) != (tc.kernel != "") {
			t.Errorf("%s: %+v, %v", name, d, err)
		}
	}
}

func TestChainNotNetbooting(t *testing.T) {
	lease := &plugin.Lease{Address: "10.0.0.10/24"}
	for name, d := range map[string]plugin.Decision{
		"lease only":      {Lease: lease},
		"lease and boot":  {Lease: lease, Kernel: "k"},
		"unknown profile": {Lease: lease, Profile: "missing"},
	} {
		c := &backend.Chain{}
		c.Add("x", fixed{d: d})
		got, err := c.Lookup(context.Background(), &plugin.Request{})
		if err != nil || got.Lease != lease || got.Kernel != "" || got.Profile != "" {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

const staticConfig = `
interface: eth0
data_dir: /srv
lookup_timeout: 3s
profiles:
  alpine:
    kernel: alpine/vmlinuz
    initrd: [alpine/initramfs]
    cmdline: console=ttyS0
    arch:
      efi-arm64: { kernel: alpine/Image }
      bios: { script: "exit" }
  armonly:
    arch:
      efi-arm64: { kernel: alpine/Image }
backends:
  - type: static
    hosts:
      - { mac: "52-54-00-12-34-56", profile: alpine }
      - { uuid: "ABCD", profile: armonly }
`

func load(t *testing.T, yaml string) (*backend.Chain, error) {
	t.Helper()
	c, err := config.Parse([]byte(yaml))
	if err != nil {
		return nil, err
	}
	return backend.New(context.Background(), c.Backends, backend.Env{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Profiles: c.Profiles})
}

func TestStatic(t *testing.T) {
	c, err := load(t, staticConfig)
	if err != nil {
		t.Fatal(err)
	}
	look := func(mac, uuid string, a plugin.Arch) (plugin.Decision, error) {
		return c.Lookup(context.Background(), &plugin.Request{MAC: mac, UUID: uuid, Arch: a})
	}
	const known = "52:54:00:12:34:56"

	d, err := look(known, "", plugin.ArchEFIARM64)
	if err != nil || d.Kernel != "alpine/Image" || d.Cmdline != "console=ttyS0" || len(d.Initrd) != 1 {
		t.Errorf("arm: %+v %v", d, err)
	}
	d, err = look(known, "", plugin.ArchBIOS)
	if err != nil || d.Script != "exit" || d.Kernel != "" || d.Cmdline != "" {
		t.Errorf("bios: %+v %v", d, err)
	}
	if _, err = look("00:00:00:00:00:01", "", plugin.ArchBIOS); !errors.Is(err, plugin.ErrNoMatch) {
		t.Errorf("unknown host: %v", err)
	}
	// A known host whose profile lacks the arch is an error, not a fall through.
	if _, err = look("00:00:00:00:00:01", "abcd", plugin.ArchBIOS); err == nil || errors.Is(err, plugin.ErrNoMatch) {
		t.Errorf("unsupported arch: %v", err)
	}

	problems := c.Check(fstest.MapFS{"alpine/vmlinuz": {}, "alpine/Image": {}})
	if len(problems) != 1 || !strings.Contains(problems[0].Error(), "alpine/initramfs") {
		t.Errorf("check: %v", problems)
	}
}

func TestBadConfig(t *testing.T) {
	const head = "interface: e\ndata_dir: /d\nbackends:\n"
	const static = head + "  - {type: static}\nprofiles: "
	for name, y := range map[string]string{
		"typo at top":      "interfce: e\ndata_dir: /d\nbackends: [{type: static}]",
		"mode":             "mode: authoritative\n" + head + "  - {type: static}",
		"unknown type":     head + "  - {type: nope}",
		"typo in backend":  head + "  - {type: static, hots: []}",
		"unknown default":  head + "  - {type: static, default: nope}",
		"unknown profile":  head + "  - {type: static, hosts: [{mac: '52:54:00:12:34:56', profile: nope}]}",
		"typo in profile":  static + "{a: {kernal: k}}",
		"two boot kinds":   static + "{a: {kernel: k, script: s}}",
		"empty profile":    static + "{a: {}}",
		"unknown arch":     static + "{a: {kernel: k, arch: {mips: {kernel: k}}}}",
		"http without url": head + "  - {type: http}",
	} {
		if _, err := load(t, y); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestChainProfiles(t *testing.T) {
	lease := &plugin.Lease{Address: "10.0.0.9/24"}
	next := fixed{d: plugin.Decision{Kernel: "fallback"}}
	profiles := profile.Set{"alpine": {Kernel: "alpine/vmlinuz", Arch: map[plugin.Arch]profile.Target{
		plugin.ArchEFIARM64: {Kernel: "alpine/Image"},
	}}}
	look := func(d plugin.Decision) (plugin.Decision, error) {
		c := &backend.Chain{Profiles: profiles}
		c.Add("first", fixed{d: d})
		c.Add("second", next)
		return c.Lookup(context.Background(), &plugin.Request{Arch: plugin.ArchEFIARM64})
	}

	d, err := look(plugin.Decision{Profile: "alpine", Lease: lease})
	if err != nil || d.Kernel != "alpine/Image" || d.Profile != "" || d.Lease != lease {
		t.Errorf("resolve: %+v %v", d, err)
	}
	// Neither mistake may fall through to the next backend.
	for _, bad := range []plugin.Decision{{Profile: "nope"}, {Profile: "alpine", Cmdline: "x"}, {Profile: "alpine", Kernel: "k"}} {
		if d, err := look(bad); err == nil || errors.Is(err, plugin.ErrNoMatch) {
			t.Errorf("%+v: got %+v %v", bad, d, err)
		}
	}
}

func TestHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req plugin.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.MAC {
		case "hit":
			io.WriteString(w, `{"kernel":"k"}`)
		case "miss":
			w.WriteHeader(http.StatusNotFound)
		case "typo":
			io.WriteString(w, `{"kernal":"k"}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	b := &httpapi.Backend{URL: srv.URL, Client: srv.Client()}
	for mac, want := range map[string]struct{ ok, noMatch bool }{
		"hit": {true, false}, "miss": {false, true}, "typo": {false, false}, "boom": {false, false},
	} {
		_, err := b.Lookup(context.Background(), &plugin.Request{MAC: mac})
		if (err == nil) != want.ok || errors.Is(err, plugin.ErrNoMatch) != want.noMatch {
			t.Errorf("%s: %v", mac, err)
		}
	}
}
