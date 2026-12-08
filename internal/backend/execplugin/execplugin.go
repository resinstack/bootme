// Package execplugin is a backend that runs a long-lived plugin binary and
// speaks newline-delimited JSON with it.
package execplugin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/the-maldridge/bootme/internal/backend"
	"github.com/the-maldridge/bootme/plugin"
)

func init() {
	backend.Register("exec", func(ctx context.Context, raw []byte, env backend.Env) (plugin.Backend, error) {
		var c struct {
			Type    string          `yaml:"type"`
			Command string          `yaml:"command"`
			Args    []string        `yaml:"args"`
			Config  yaml.RawMessage `yaml:"config"`
		}
		if err := backend.Decode(raw, &c); err != nil {
			return nil, err
		}
		if c.Command == "" {
			return nil, errors.New("command is required")
		}
		var cfg json.RawMessage
		if len(c.Config) > 0 {
			j, err := yaml.YAMLToJSON(c.Config)
			if err != nil {
				return nil, fmt.Errorf("config: %w", err)
			}
			cfg = j
		}
		return Start(ctx, Options{Command: c.Command, Args: c.Args, Config: cfg, HTTPBase: env.HTTPBase, Log: env.Log})
	})
}

// Options configures a plugin.
type Options struct {
	Command  string // looked up on PATH
	Args     []string
	Config   json.RawMessage
	HTTPBase string
	Log      *slog.Logger
}

const (
	handshakeTimeout = 10 * time.Second
	shutdownGrace    = 3 * time.Second
	maxBackoff       = 30 * time.Second
	minBackoff       = 500 * time.Millisecond
)

var errDown = errors.New("plugin is not running")

// Plugin supervises a plugin process.
type Plugin struct {
	opts   Options
	path   string
	nextID atomic.Uint64
	stop   context.CancelFunc
	done   chan struct{} // closed when the supervisor has finished

	mu  sync.Mutex
	cur *process // nil while restarting
}

// Start runs the plugin and completes the handshake.
func Start(ctx context.Context, o Options) (*Plugin, error) {
	path, err := exec.LookPath(o.Command)
	if err != nil {
		return nil, err
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	p := &Plugin{opts: o, path: path, done: make(chan struct{})}
	first, err := p.spawn(ctx)
	if err != nil {
		return nil, err
	}
	p.cur = first
	sctx, stop := context.WithCancel(context.Background())
	p.stop = stop
	go p.supervise(sctx, first)
	return p, nil
}

func (p *Plugin) supervise(ctx context.Context, proc *process) {
	defer close(p.done)
	backoff := minBackoff
	for {
		started := time.Now()
		select {
		case <-ctx.Done():
			proc.shutdown()
			return
		case <-proc.dead:
		}
		p.setCurrent(nil)
		p.opts.Log.Error("plugin exited, restarting", "error", proc.err)
		if time.Since(started) > time.Minute {
			backoff = minBackoff
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, maxBackoff)
			next, err := p.spawn(ctx)
			if err == nil {
				proc = next
				p.setCurrent(proc)
				p.opts.Log.Info("plugin restarted")
				break
			}
			p.opts.Log.Error("plugin restart failed", "error", err)
		}
	}
}

func (p *Plugin) setCurrent(proc *process) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cur = proc
}

// Lookup sends one request and waits for its reply or ctx.
func (p *Plugin) Lookup(ctx context.Context, r *plugin.Request) (plugin.Decision, error) {
	p.mu.Lock()
	proc := p.cur
	p.mu.Unlock()
	if proc == nil {
		return plugin.Decision{}, errDown
	}

	id := p.nextID.Add(1)
	line, err := encode(plugin.Message{Type: plugin.TypeLookup, ID: id, Request: r})
	if err != nil {
		return plugin.Decision{}, err
	}
	ch := proc.expect(id)
	defer proc.forget(id)

	select {
	case proc.out <- line:
	case <-proc.dead:
		return plugin.Decision{}, errDown
	case <-ctx.Done():
		return plugin.Decision{}, fmt.Errorf("plugin is not reading: %w", ctx.Err())
	}

	select {
	case rep := <-ch:
		switch {
		case rep.Error != "":
			return plugin.Decision{}, fmt.Errorf("plugin: %s", rep.Error)
		case rep.NoMatch:
			return plugin.Decision{}, plugin.ErrNoMatch
		case rep.Decision != nil:
			return *rep.Decision, nil
		}
		return plugin.Decision{}, errors.New("plugin sent an empty reply")
	case <-proc.dead:
		return plugin.Decision{}, errDown
	case <-ctx.Done():
		return plugin.Decision{}, ctx.Err()
	}
}

// Close stops the plugin.
func (p *Plugin) Close() error {
	p.stop()
	<-p.done
	return nil
}

func encode(m plugin.Message) ([]byte, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if len(b) >= plugin.MaxMessageSize {
		return nil, errors.New("message too large")
	}
	return append(b, '\n'), nil
}

// process is one run of the plugin binary.
type process struct {
	cmd       *exec.Cmd
	out       chan []byte // lines for the writer goroutine
	closeIn   func() error
	dead      chan struct{}
	err       error // why it died; read only after dead is closed
	closeOnce sync.Once

	mu      sync.Mutex
	pending map[uint64]chan plugin.Reply
}

func (proc *process) expect(id uint64) <-chan plugin.Reply {
	proc.mu.Lock()
	defer proc.mu.Unlock()
	ch := make(chan plugin.Reply, 1)
	proc.pending[id] = ch
	return ch
}

func (proc *process) forget(id uint64) {
	proc.mu.Lock()
	defer proc.mu.Unlock()
	delete(proc.pending, id)
}

// deliver hands a reply to its waiter. Late and unknown replies are dropped.
func (proc *process) deliver(rep plugin.Reply) {
	proc.mu.Lock()
	defer proc.mu.Unlock()
	if ch, ok := proc.pending[rep.ID]; ok {
		delete(proc.pending, rep.ID)
		ch <- rep
	}
}

func (proc *process) shutdown() {
	proc.closeOnce.Do(func() { _ = proc.closeIn() })
	select {
	case <-proc.dead:
	case <-time.After(shutdownGrace):
		_ = proc.cmd.Process.Kill()
		<-proc.dead
	}
}

type logWriter struct{ log *slog.Logger }

func (w logWriter) Write(b []byte) (int, error) {
	for line := range strings.Lines(string(b)) {
		w.log.Info("plugin stderr", "line", strings.TrimRight(line, "\n"))
	}
	return len(b), nil
}

func (p *Plugin) spawn(ctx context.Context) (*process, error) {
	cmd := exec.Command(p.path, p.opts.Args...)
	cmd.Stderr = logWriter{p.opts.Log}
	// Do not let a grandchild holding stderr stall Wait.
	cmd.WaitDelay = shutdownGrace
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// Our own pipe, so that Wait does not close it under the reader.
	stdout, childOut, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = childOut
	err = cmd.Start()
	childOut.Close()
	if err != nil {
		stdout.Close()
		return nil, err
	}

	proc := &process{
		cmd:     cmd,
		out:     make(chan []byte),
		closeIn: stdin.Close,
		dead:    make(chan struct{}),
		pending: map[uint64]chan plugin.Reply{},
	}

	ready := make(chan error, 1)
	readDone := make(chan error, 1)
	exited := make(chan error, 1)

	go func() {
		err := cmd.Wait()
		// Drain what is buffered, then stop even if a grandchild holds the pipe.
		_ = stdout.SetReadDeadline(time.Now().Add(time.Second))
		exited <- err
	}()

	go func() {
		defer stdout.Close()
		sc := bufio.NewScanner(stdout)
		sc.Buffer(nil, plugin.MaxMessageSize)
		handshaken := false
		var failure error
		for sc.Scan() {
			if len(strings.TrimSpace(sc.Text())) == 0 {
				continue
			}
			var rep plugin.Reply
			if err := json.Unmarshal(sc.Bytes(), &rep); err != nil {
				failure = fmt.Errorf("bad output from plugin: %w", err)
				break
			}
			if handshaken {
				proc.deliver(rep)
				continue
			}
			if rep.Type != plugin.TypeReady {
				failure = fmt.Errorf("handshake refused: %q", rep.Error)
				break
			}
			handshaken = true
			ready <- nil
		}
		if failure == nil {
			failure = sc.Err()
		}
		readDone <- failure
	}()

	// Reap: whichever of reader or process ends first takes the other down.
	go func() {
		var readErr, waitErr error
		select {
		case readErr = <-readDone:
			_ = cmd.Process.Kill()
			waitErr = <-exited
		case waitErr = <-exited:
			readErr = <-readDone
		}
		proc.err = errors.Join(readErr, waitErr)
		if proc.err == nil {
			proc.err = errors.New("exited")
		}
		close(proc.dead)
	}()

	// The single writer.
	go func() {
		for {
			select {
			case line := <-proc.out:
				if _, err := stdin.Write(line); err != nil {
					_ = cmd.Process.Kill()
					return
				}
			case <-proc.dead:
				return
			}
		}
	}()

	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	fail := func(err error) (*process, error) {
		_ = cmd.Process.Kill()
		<-proc.dead
		return nil, fmt.Errorf("plugin %s: %w", p.opts.Command, err)
	}
	hello, err := encode(plugin.Message{
		Type:     plugin.TypeInit,
		Version:  plugin.ProtocolVersion,
		Config:   p.opts.Config,
		HTTPBase: p.opts.HTTPBase,
	})
	if err != nil {
		return fail(err)
	}
	select {
	case proc.out <- hello:
	case <-proc.dead:
		return fail(proc.err)
	case <-hctx.Done():
		return fail(hctx.Err())
	}
	select {
	case <-ready:
		return proc, nil
	case <-proc.dead:
		return fail(proc.err)
	case <-hctx.Done():
		return fail(fmt.Errorf("handshake: %w", hctx.Err()))
	}
}
