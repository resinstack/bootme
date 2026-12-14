// Command bootme netboots hosts with DHCP or proxyDHCP, TFTP and HTTP.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/the-maldridge/bootme/internal/backend"
	_ "github.com/the-maldridge/bootme/internal/backend/execplugin"
	_ "github.com/the-maldridge/bootme/internal/backend/httpapi"
	_ "github.com/the-maldridge/bootme/internal/backend/static"
	"github.com/the-maldridge/bootme/internal/boot"
	"github.com/the-maldridge/bootme/internal/config"
	"github.com/the-maldridge/bootme/internal/dhcp"
	"github.com/the-maldridge/bootme/internal/httpd"
	"github.com/the-maldridge/bootme/internal/tftpd"
	"github.com/the-maldridge/bootme/plugin"
)

const usage = `usage:
  bootme [-config file] [-debug]                       serve
  bootme -version                                      print the version
  bootme render [-config file] -mac MAC [-arch ARCH]   show what a host would get
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	args := os.Args[1:]
	run := serve
	if len(args) > 0 && args[0] == "render" {
		run, args = render, args[1:]
	}
	if err := run(ctx, args); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "bootme:", err)
		os.Exit(1)
	}
}

// version is set at release time with -ldflags "-X main.version=...".
var version = ""

// buildVersion reports the release version, or what the Go toolchain
// recorded for builds made with go install or go build.
func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

type app struct {
	cfg       *config.Config
	chain     *backend.Chain
	service   *boot.Service
	responder dhcp.Responder
	auth      *dhcp.Authoritative // nil in proxy mode
	delay     time.Duration
	root      *os.Root
	log       *slog.Logger
	ip        netip.Addr
	httpBase  string
}

func (a *app) close() {
	_ = a.chain.Close()
	_ = a.root.Close()
}

func setup(ctx context.Context, path string, debug bool, logw io.Writer) (*app, error) {
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(logw, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	ip, err := cfg.ServerIP()
	if err != nil {
		return nil, err
	}
	httpBase, err := cfg.HTTPBase(ip)
	if err != nil {
		return nil, err
	}
	var prefix netip.Prefix
	if cfg.Mode == config.ModeAuthoritative {
		if prefix, err = cfg.ServerPrefix(ip); err != nil {
			return nil, err
		}
		if r := cfg.DHCP.Router; r.IsValid() && !prefix.Contains(r) {
			return nil, fmt.Errorf("dhcp.router %s is not in %s", r, prefix.Masked())
		}
	}
	root, err := os.OpenRoot(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("data_dir: %w", err)
	}
	chain, err := backend.New(ctx, cfg.Backends, backend.Env{HTTPBase: httpBase, Log: log, Profiles: cfg.Profiles})
	if err != nil {
		root.Close()
		return nil, err
	}
	service := boot.New(chain, cfg.Loaders, httpBase, cfg.LookupTimeout)
	a := &app{
		cfg:      cfg,
		chain:    chain,
		service:  service,
		root:     root,
		log:      log,
		ip:       ip,
		httpBase: httpBase,
	}
	if cfg.Mode == config.ModeProxy {
		a.responder = &dhcp.Proxy{IP: ip, Boot: service, Log: log}
		return a, nil
	}
	d := cfg.DHCP
	a.auth = &dhcp.Authoritative{
		Prefix: prefix,
		Network: dhcp.Network{
			LeaseTime:    d.LeaseTime,
			Router:       d.Router,
			DNS:          d.DNS,
			Domain:       d.Domain,
			DomainSearch: d.DomainSearch,
			NTP:          d.NTP,
		},
		Boot: service,
		Log:  log,
	}
	a.responder, a.delay = a.auth, d.ReplyDelay
	return a, nil
}

// check logs likely mistakes without refusing to start.
func (a *app) check() {
	data := a.root.FS()
	for _, arch := range plugin.Arches {
		name := a.service.Loaders()[arch]
		if _, err := fs.Stat(data, boot.DataPath(name)); err != nil {
			a.log.Warn("iPXE loader not found; hosts of this arch cannot chainload", "arch", arch, "file", name)
		}
	}
	for _, err := range a.chain.Check(data) {
		a.log.Warn("configuration check", "error", err)
	}
}

func serve(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("bootme", flag.ContinueOnError)
	path := flags.String("config", "/etc/bootme/config.yaml", "configuration file")
	debug := flags.Bool("debug", false, "log ignored clients too")
	showVersion := flags.Bool("version", false, "print the version and exit")
	flags.Usage = func() {
		fmt.Fprint(flags.Output(), usage)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unknown argument %q", flags.Arg(0))
	}
	if *showVersion {
		fmt.Println("bootme", buildVersion())
		return nil
	}

	a, err := setup(ctx, *path, *debug, os.Stderr)
	if err != nil {
		return err
	}
	defer a.close()
	a.check()

	tconn, err := tftpd.Listen(a.cfg.TFTP.Listen)
	if err != nil {
		return fmt.Errorf("tftp: %w", err)
	}
	defer tconn.Close()
	hl, err := net.Listen("tcp", a.cfg.HTTP.Listen)
	if err != nil {
		return fmt.Errorf("http: %w", err)
	}
	defer hl.Close()

	// Any service failing stops the others.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	services := []func() error{
		func() error { return tftpd.Serve(ctx, tconn, a.root, a.log) },
		func() error { return httpd.Serve(ctx, hl, httpd.Handler(a.service, a.root, a.log)) },
		func() error { return dhcp.Serve(ctx, a.cfg.Interface, a.responder, a.delay, a.log) },
	}
	errs := make(chan error, len(services))
	for _, s := range services {
		go func() {
			errs <- s()
			cancel()
		}()
	}
	a.log.Info("serving", "version", buildVersion(), "mode", a.cfg.Mode, "interface", a.cfg.Interface, "address", a.ip,
		"reply_delay", a.delay, "http", a.httpBase, "data_dir", a.cfg.DataDir)

	var all []error
	for range services {
		all = append(all, <-errs)
	}
	return errors.Join(all...)
}

// noArch asks render about a host that is not netbooting.
const noArch = "none"

func render(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("bootme render", flag.ContinueOnError)
	path := flags.String("config", "/etc/bootme/config.yaml", "configuration file")
	mac := flags.String("mac", "", "client MAC address (required)")
	arch := flags.String("arch", string(plugin.ArchEFIX8664),
		"bios, efi-x86_64, efi-arm64, or none for a running system (authoritative mode)")
	uuid := flags.String("uuid", "", "client UUID")
	if err := flags.Parse(args); err != nil {
		return err
	}
	hw, err := net.ParseMAC(*mac)
	if err != nil {
		return fmt.Errorf("-mac: %w", err)
	}
	request := plugin.Request{MAC: hw.String(), UUID: *uuid}
	if *arch != noArch {
		request.Arch, request.VendorClass = plugin.Arch(*arch), "PXEClient"
		if !request.Arch.Valid() {
			return fmt.Errorf("-arch: unknown arch %q", *arch)
		}
	}

	a, err := setup(ctx, *path, false, os.Stderr)
	if err != nil {
		return err
	}
	defer a.close()
	a.check()
	if a.auth == nil && request.Arch == "" {
		return errors.New("-arch none: proxy mode ignores hosts that are not netbooting")
	}

	preview, err := a.service.Preview(ctx, request)
	if errors.Is(err, plugin.ErrNoMatch) {
		return fmt.Errorf("%s: no backend match; bootme would not reply", hw)
	}
	if err != nil {
		return err
	}
	if a.auth != nil {
		if preview.Lease == nil {
			return fmt.Errorf("%s: no address; bootme would not reply", hw)
		}
		as, err := a.auth.Assign(preview.Lease)
		if err != nil {
			return fmt.Errorf("%s: %w", hw, err)
		}
		printAssignment(as)
	} else if preview.BootFile == "" {
		return fmt.Errorf("%s: nothing to boot; bootme would not reply", hw)
	}
	if preview.BootFile != "" {
		fmt.Printf("boot file: %s\n", preview.BootFile)
	}
	if preview.Script != "" {
		fmt.Printf("\n%s", preview.Script)
	}
	return nil
}

func printAssignment(as dhcp.Assignment) {
	fmt.Printf("address: %s\n", as.Address)
	if as.Hostname != "" {
		fmt.Printf("hostname: %s\n", as.Hostname)
	}
	if as.Router.IsValid() {
		fmt.Printf("router: %s\n", as.Router)
	}
	for _, d := range as.DNS {
		fmt.Printf("dns: %s\n", d)
	}
}
