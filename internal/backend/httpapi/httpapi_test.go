package httpapi_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goccy/go-yaml"

	"github.com/the-maldridge/bootme/internal/backend"
	_ "github.com/the-maldridge/bootme/internal/backend/httpapi"
	"github.com/the-maldridge/bootme/internal/profile"
	"github.com/the-maldridge/bootme/plugin"
)

func build(config string) (*backend.Chain, error) {
	return backend.New(context.Background(), []yaml.RawMessage{yaml.RawMessage(config)}, backend.Env{
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Profiles: profile.Set{"alpine": {Kernel: "vmlinuz"}},
	})
}

func TestHeaders(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header
		io.WriteString(w, `{"profile":"alpine"}`)
	}))
	defer srv.Close()
	t.Setenv("BOOTME_TEST_TOKEN", "s3cret")

	c, err := build("type: http\nurl: " + srv.URL + "\nheaders:\n" +
		"  Authorization: Token ${BOOTME_TEST_TOKEN}\n" +
		"  X-Literal: pa$word $HOME\n")
	if err != nil {
		t.Fatal(err)
	}
	d, err := c.Lookup(context.Background(), &plugin.Request{Arch: plugin.ArchBIOS})
	if err != nil || d.Kernel != "vmlinuz" {
		t.Fatalf("lookup: %+v %v", d, err)
	}
	for name, want := range map[string]string{
		"Authorization": "Token s3cret",
		"X-Literal":     "pa$word $HOME",
		"Content-Type":  "application/json",
	} {
		if got.Get(name) != want {
			t.Errorf("%s = %q, want %q", name, got.Get(name), want)
		}
	}

	if _, err := build("type: http\nurl: " + srv.URL + "\nheaders: {A: '${BOOTME_TEST_UNSET}'}\n"); err == nil {
		t.Error("unset variable accepted")
	}
}
