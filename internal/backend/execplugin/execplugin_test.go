package execplugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/the-maldridge/bootme/internal/backend"
	"github.com/the-maldridge/bootme/plugin"
)

// The test binary doubles as the plugin when helperEnv is set.
const helperEnv = "BOOTME_TEST_PLUGIN"

type helper struct {
	stdout *os.File // the real protocol stream, to corrupt it on purpose
	config string
}

func (h *helper) Init(_ context.Context, c json.RawMessage, base string) error {
	h.config = string(c) + "|" + base
	if string(c) == `{"fail":true}` {
		return errors.New("told to fail")
	}
	return nil
}

func (h *helper) Lookup(_ context.Context, r *plugin.Request) (plugin.Decision, error) {
	switch r.MAC {
	case "miss":
		return plugin.Decision{}, plugin.ErrNoMatch
	case "error":
		return plugin.Decision{}, errors.New("kaboom")
	case "slow":
		time.Sleep(300 * time.Millisecond)
	case "hang":
		time.Sleep(time.Hour)
	case "crash":
		os.Exit(3)
	case "garbage":
		fmt.Fprintln(h.stdout, "this is not json")
		time.Sleep(time.Hour)
	case "print":
		fmt.Println("stray print must not break the protocol")
	case "config":
		return plugin.Decision{Kernel: h.config}, nil
	}
	return plugin.Decision{Kernel: r.MAC}, nil
}

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) != "" {
		if err := plugin.Serve(&helper{stdout: os.Stdout}); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Setenv(helperEnv, "1")
	os.Exit(m.Run())
}

func start(t *testing.T, cfg string) (*Plugin, error) {
	t.Helper()
	p, err := Start(context.Background(), Options{
		Command:  os.Args[0],
		Config:   json.RawMessage(cfg),
		HTTPBase: "http://x",
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err == nil {
		t.Cleanup(func() { p.Close() })
	}
	return p, err
}

func look(p *Plugin, mac string, d time.Duration) (plugin.Decision, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return p.Lookup(ctx, &plugin.Request{MAC: mac})
}

func TestProtocol(t *testing.T) {
	p, err := start(t, `{"a":1}`)
	if err != nil {
		t.Fatal(err)
	}
	if d, err := look(p, "config", time.Second); err != nil || d.Kernel != `{"a":1}|http://x` {
		t.Errorf("init: %+v %v", d, err)
	}
	if _, err := look(p, "miss", time.Second); !errors.Is(err, plugin.ErrNoMatch) {
		t.Errorf("miss: %v", err)
	}
	if _, err := look(p, "error", time.Second); err == nil || errors.Is(err, plugin.ErrNoMatch) {
		t.Errorf("error: %v", err)
	}
	if d, err := look(p, "print", time.Second); err != nil || d.Kernel != "print" {
		t.Errorf("print: %+v %v", d, err)
	}

	// A slow lookup must not hold up a later one.
	slow := make(chan error, 1)
	go func() {
		d, err := look(p, "slow", 2*time.Second)
		if err == nil && d.Kernel != "slow" {
			err = fmt.Errorf("got %q", d.Kernel)
		}
		slow <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if d, err := look(p, "fast", 100*time.Millisecond); err != nil || d.Kernel != "fast" {
		t.Errorf("fast: %+v %v", d, err)
	}
	if err := <-slow; err != nil {
		t.Errorf("slow: %v", err)
	}

	if _, err := look(p, "hang", 50*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("hang: %v", err)
	}
	if d, err := look(p, "after", time.Second); err != nil || d.Kernel != "after" {
		t.Errorf("after hang: %+v %v", d, err)
	}
}

func TestRestart(t *testing.T) {
	for _, how := range []string{"crash", "garbage"} {
		t.Run(how, func(t *testing.T) {
			p, err := start(t, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := look(p, how, 5*time.Second); !errors.Is(err, errDown) {
				t.Fatalf("lookup during %s: %v", how, err)
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				d, err := look(p, "back", time.Second)
				if err == nil && d.Kernel == "back" {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("not restarted: %v", err)
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

func TestStartFailures(t *testing.T) {
	if _, err := Start(context.Background(), Options{Command: "bootme-no-such-plugin"}); err == nil {
		t.Error("missing binary accepted")
	}
	if _, err := start(t, `{"fail":true}`); err == nil {
		t.Error("failed init accepted")
	}
	if _, err := Start(context.Background(), Options{Command: "true"}); err == nil {
		t.Error("plugin that exits immediately accepted")
	}
}

// The YAML path: config block to JSON.
func TestFromConfig(t *testing.T) {
	raw := yaml.RawMessage("type: exec\ncommand: " + os.Args[0] + "\nconfig:\n  site: lab\n  n: [1, 2]\n")
	c, err := backend.New(context.Background(), []yaml.RawMessage{raw},
		backend.Env{HTTPBase: "http://y", Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	d, err := c.Lookup(context.Background(), &plugin.Request{MAC: "config", Arch: plugin.ArchBIOS})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(d.Kernel[:len(d.Kernel)-len("|http://y")]), &got); err != nil || got["site"] != "lab" {
		t.Errorf("config = %q (%v)", d.Kernel, err)
	}
}
