// Command bootme netboots hosts with proxyDHCP, TFTP and HTTP.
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
	"os"
	"os/signal"
	"syscall"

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
  bootme render [-config file] -mac MAC [-arch ARCH]   show what a host would boot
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

type app struct {
	cfg      *config.Config
	chain    *backend.Chain
	service  *boot.Service
	proxy    *dhcp.Proxy
	root     *os.Root
	log      *slog.Logger
	httpBase string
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
	return &app{
		cfg:      cfg,
		chain:    chain,
		service:  service,
		proxy:    &dhcp.Proxy{IP: ip, Boot: service, Log: log},
		root:     root,
		log:      log,
		httpBase: httpBase,
	}, nil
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
		func() error { return dhcp.Serve(ctx, a.cfg.Interface, a.proxy, 0, a.log) },
	}
	errs := make(chan error, len(services))
	for _, s := range services {
		go func() {
			errs <- s()
			cancel()
		}()
	}
	a.log.Info("serving", "interface", a.cfg.Interface, "address", a.proxy.IP, "http", a.httpBase, "data_dir", a.cfg.DataDir)

	var all []error
	for range services {
		all = append(all, <-errs)
	}
	return errors.Join(all...)
}

func render(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("bootme render", flag.ContinueOnError)
	path := flags.String("config", "/etc/bootme/config.yaml", "configuration file")
	mac := flags.String("mac", "", "client MAC address (required)")
	arch := flags.String("arch", string(plugin.ArchEFIX8664), "bios, efi-x86_64 or efi-arm64")
	uuid := flags.String("uuid", "", "client UUID")
	if err := flags.Parse(args); err != nil {
		return err
	}
	hw, err := net.ParseMAC(*mac)
	if err != nil {
		return fmt.Errorf("-mac: %w", err)
	}
	if !plugin.Arch(*arch).Valid() {
		return fmt.Errorf("-arch: unknown arch %q", *arch)
	}

	a, err := setup(ctx, *path, false, os.Stderr)
	if err != nil {
		return err
	}
	defer a.close()
	a.check()

	preview, err := a.service.Preview(ctx, plugin.Request{
		MAC:         hw.String(),
		UUID:        *uuid,
		Arch:        plugin.Arch(*arch),
		VendorClass: "PXEClient",
	})
	if errors.Is(err, plugin.ErrNoMatch) {
		return fmt.Errorf("%s: no backend match; bootme would not reply", hw)
	}
	if err != nil {
		return err
	}
	if preview.BootFile == "" {
		return fmt.Errorf("%s: nothing to boot; bootme would not reply", hw)
	}
	fmt.Printf("boot file: %s\n", preview.BootFile)
	if preview.Script != "" {
		fmt.Printf("\n%s", preview.Script)
	}
	return nil
}
