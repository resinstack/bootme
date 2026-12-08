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

	"github.com/the-maldridge/bootme/internal/backend"
	"github.com/the-maldridge/bootme/plugin"
)

func init() {
	backend.Register("http", func(_ context.Context, raw []byte, _ backend.Env) (plugin.Backend, error) {
		var c struct {
			Type string `yaml:"type"`
			URL  string `yaml:"url"`
		}
		if err := backend.Decode(raw, &c); err != nil {
			return nil, err
		}
		if c.URL == "" {
			return nil, errors.New("url is required")
		}
		return &Backend{URL: c.URL, Client: http.DefaultClient}, nil
	})
}

// Backend POSTs each request as JSON. 200 carries a Decision and 404 means no
// match.
type Backend struct {
	URL    string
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
