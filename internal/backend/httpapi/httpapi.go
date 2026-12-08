// Package httpapi is a backend that asks a remote HTTP service.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"

	"github.com/the-maldridge/bootme/internal/backend"
	"github.com/the-maldridge/bootme/plugin"
)

const maxIdleConns = 64

func init() {
	backend.Register("http", func(_ context.Context, raw []byte, _ backend.Env) (plugin.Backend, error) {
		var c struct {
			Type    string            `yaml:"type"`
			URL     string            `yaml:"url"`
			Headers map[string]string `yaml:"headers"`
		}
		if err := backend.Decode(raw, &c); err != nil {
			return nil, err
		}
		if c.URL == "" {
			return nil, errors.New("url is required")
		}
		header := http.Header{}
		for name, value := range c.Headers {
			v, err := expandEnv(value)
			if err != nil {
				return nil, fmt.Errorf("header %s: %w", name, err)
			}
			header.Set(name, v)
		}
		// A rack powering on means many lookups at once; the default keeps
		// only two connections open between them.
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.MaxIdleConnsPerHost = maxIdleConns
		return &Backend{URL: c.URL, Header: header, Client: &http.Client{Transport: transport}}, nil
	})
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnv replaces ${NAME} with the environment variable, which must be set.
// Any other dollar sign is left alone.
func expandEnv(s string) (string, error) {
	var missing error
	out := envRef.ReplaceAllStringFunc(s, func(ref string) string {
		name := ref[2 : len(ref)-1]
		v := os.Getenv(name)
		if v == "" {
			missing = fmt.Errorf("environment variable %s is not set", name)
		}
		return v
	})
	return out, missing
}

// Backend POSTs each request as JSON. 200 carries a Decision and 404 means no
// match.
type Backend struct {
	URL    string
	Header http.Header // sent with every request
	Client *http.Client
}

// Lookup asks the remote service.
func (b *Backend) Lookup(ctx context.Context, r *plugin.Request) (plugin.Decision, error) {
	var d plugin.Decision
	body, err := json.Marshal(r)
	if err != nil {
		return d, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.URL, bytes.NewReader(body))
	if err != nil {
		return d, err
	}
	if b.Header != nil {
		req.Header = b.Header.Clone()
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := b.Client.Do(req)
	if err != nil {
		return d, err
	}
	defer res.Body.Close()

	switch res.StatusCode {
	case http.StatusOK:
		dec := json.NewDecoder(io.LimitReader(res.Body, plugin.MaxMessageSize))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&d); err != nil {
			return d, fmt.Errorf("bad response: %w", err)
		}
		return d, nil
	case http.StatusNotFound:
		return d, plugin.ErrNoMatch
	default:
		return d, fmt.Errorf("unexpected status %s", res.Status)
	}
}
