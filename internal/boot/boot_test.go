package boot

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/the-maldridge/bootme/plugin"
)

type fixed struct {
	d     plugin.Decision
	err   error
	delay time.Duration
}

func (f fixed) Lookup(context.Context, *plugin.Request) (plugin.Decision, error) {
	time.Sleep(f.delay) // deliberately ignores ctx
	return f.d, f.err
}

const base = "http://10.0.0.5:8080"

func TestRender(t *testing.T) {
	d := plugin.Decision{
		Kernel:  "/alpine/vm linuz",
		Initrd:  []string{"alpine/initramfs", "https://mirror.example/extra"},
		Cmdline: "repo={{.HTTPBase}}/files/apks\nid={{.MAC}}\n",
	}
	got, err := Render(d, Vars{HTTPBase: base, MAC: "52:54:00:12:34:56", Arch: plugin.ArchEFIX8664})
	if err != nil {
		t.Fatal(err)
	}
	want := `#!ipxe
kernel ` + base + `/files/alpine/vm%20linuz initrd=initrd.magic repo=` + base + `/files/apks id=52:54:00:12:34:56
initrd ` + base + `/files/alpine/initramfs
initrd https://mirror.example/extra
boot
`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	got, err = Render(plugin.Decision{Kernel: "k", Initrd: []string{"i"}}, Vars{HTTPBase: base, Arch: plugin.ArchBIOS})
	if err != nil || got != "#!ipxe\nkernel "+base+"/files/k\ninitrd "+base+"/files/i\nboot\n" {
		t.Errorf("bios: %q %v", got, err)
	}

	got, err = Render(plugin.Decision{Script: "echo {{.Arch}}"}, Vars{Arch: plugin.ArchEFIARM64})
	if err != nil || got != "#!ipxe\necho efi-arm64" {
		t.Errorf("script: %q %v", got, err)
	}

	if CheckTemplate("{{.Nope}}") == nil {
		t.Error("unknown variable accepted")
	}
}

func TestStages(t *testing.T) {
	s := New(fixed{d: plugin.Decision{Kernel: "k"}}, map[plugin.Arch]string{plugin.ArchEFIX8664: "snp.efi"}, base, time.Second)
	now := time.Now()
	s.now = func() time.Time { return now }
	r := &plugin.Request{MAC: "52:54:00:12:34:56", Arch: plugin.ArchEFIX8664}
	ctx := context.Background()

	if f, err := s.BootFile(ctx, r); err != nil || f != "snp.efi" {
		t.Fatalf("firmware stage: %q %v", f, err)
	}
	if _, err := s.Script(r.MAC); !errors.Is(err, ErrUnknownHost) {
		t.Fatalf("script before iPXE stage: %v", err)
	}
	r.IPXE = true
	if f, err := s.BootFile(ctx, r); err != nil || f != base+"/ipxe/"+r.MAC {
		t.Fatalf("iPXE stage: %q %v", f, err)
	}
	if _, err := s.Script(r.MAC); err != nil {
		t.Fatal(err)
	}
	now = now.Add(cacheTTL + time.Second)
	if _, err := s.Script(r.MAC); !errors.Is(err, ErrUnknownHost) {
		t.Fatalf("expired entry: %v", err)
	}
}

func TestBootFileOverrideAndTimeout(t *testing.T) {
	ctx := context.Background()
	r := &plugin.Request{MAC: "m", Arch: plugin.ArchBIOS}
	s := New(fixed{d: plugin.Decision{BootFile: "memtest"}}, nil, base, time.Second)
	if f, err := s.BootFile(ctx, r); err != nil || f != "memtest" {
		t.Errorf("bootfile: %q %v", f, err)
	}
	s = New(fixed{delay: time.Second}, nil, base, 10*time.Millisecond)
	if _, err := s.BootFile(ctx, r); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timeout: %v", err)
	}
}

func TestLeaseOnly(t *testing.T) {
	ctx := context.Background()
	lease := &plugin.Lease{Address: "10.0.0.10/24"}
	s := New(fixed{d: plugin.Decision{Lease: lease}}, nil, base, time.Second)
	r := plugin.Request{MAC: "m", Arch: plugin.ArchBIOS}
	if f, err := s.BootFile(ctx, &r); !errors.Is(err, plugin.ErrNoMatch) {
		t.Errorf("lease only: %q %v", f, err)
	}
	if p, err := s.Preview(ctx, r); err != nil || p.Lease != lease || p.BootFile != "" {
		t.Errorf("preview: %+v %v", p, err)
	}
}
