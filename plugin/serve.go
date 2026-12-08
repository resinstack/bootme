package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
)

// Initializer is implemented by backends that want their configuration.
type Initializer interface {
	// Init receives the "config" block from bootme's configuration, which may
	// be nil, and the base URL of bootme's HTTP server.
	Init(ctx context.Context, config json.RawMessage, httpBase string) error
}

// Serve runs b as an exec plugin on stdin and stdout until stdin is closed.
// It points os.Stdout at stderr so stray prints cannot corrupt the protocol.
// Anything written to stderr ends up in bootme's log.
func Serve(b Backend) error {
	out := os.Stdout
	os.Stdout = os.Stderr
	return serve(context.Background(), os.Stdin, out, b)
}

func serve(ctx context.Context, r io.Reader, w io.Writer, b Backend) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	var mu sync.Mutex
	enc := json.NewEncoder(w)
	send := func(rep Reply) error {
		mu.Lock()
		defer mu.Unlock()
		return enc.Encode(rep)
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(nil, MaxMessageSize)
	for sc.Scan() {
		var m Message
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			return fmt.Errorf("bad message: %w", err)
		}
		switch m.Type {
		case TypeInit:
			var err error
			if m.Version != ProtocolVersion {
				err = fmt.Errorf("unsupported protocol version %d", m.Version)
			} else if i, ok := b.(Initializer); ok {
				err = i.Init(ctx, m.Config, m.HTTPBase)
			}
			rep := Reply{Type: TypeReady}
			if err != nil {
				rep = Reply{Error: err.Error()}
			}
			if werr := send(rep); werr != nil {
				return werr
			}
			if err != nil {
				return err
			}
		case TypeLookup:
			if m.Request == nil {
				return errors.New("lookup without request")
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				rep := Reply{ID: m.ID}
				d, err := b.Lookup(ctx, m.Request)
				switch {
				case errors.Is(err, ErrNoMatch):
					rep.NoMatch = true
				case err != nil:
					rep.Error = err.Error()
				default:
					rep.Decision = &d
				}
				// A write failure means bootme has gone; stdin will close.
				_ = send(rep)
			}()
		}
	}
	return sc.Err()
}
