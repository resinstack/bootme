package httpd

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/the-maldridge/bootme/internal/boot"
)

type scripts map[string]string

func (s scripts) Script(mac string) (string, error) {
	if v, ok := s[mac]; ok {
		return v, nil
	}
	return "", boot.ErrUnknownHost
}

func TestRoutes(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	os.MkdirAll(data, 0o755)
	os.WriteFile(filepath.Join(data, "vm linuz"), []byte("0123456789"), 0o644)
	os.WriteFile(filepath.Join(dir, "secret"), []byte("no"), 0o644)
	os.Symlink("../secret", filepath.Join(data, "escape"))
	root, err := os.OpenRoot(data)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	h := Handler(scripts{"52:54:00:12:34:56": "#!ipxe\n"}, root, slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(h)
	defer srv.Close()

	for _, tc := range []struct {
		method, path, rng string
		status            int
		body              string
	}{
		{"GET", "/ipxe/52:54:00:12:34:56", "", 200, "#!ipxe\n"},
		{"GET", "/ipxe/52-54-00-12-34-56", "", 200, "#!ipxe\n"},
		{"GET", "/ipxe/00:00:00:00:00:01", "", 404, ""},
		{"GET", "/ipxe/nonsense", "", 400, ""},
		{"GET", "/files/vm%20linuz", "", 200, "0123456789"},
		{"GET", "/files/vm%20linuz", "bytes=2-4", 206, "234"},
		{"HEAD", "/files/vm%20linuz", "", 200, ""},
		{"POST", "/files/vm%20linuz", "", 405, ""},
		{"GET", "/files/escape", "", 500, ""},
		{"GET", "/files/..%2fsecret", "", 500, ""},
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path, nil)
		if tc.rng != "" {
			req.Header.Set("Range", tc.rng)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		// Refusals may use any error status, as long as nothing leaks.
		if tc.status == 500 {
			if res.StatusCode < 400 || string(body) == "no" {
				t.Errorf("%s: served %d %q", tc.path, res.StatusCode, body)
			}
			continue
		}
		if res.StatusCode != tc.status || (tc.body != "" && string(body) != tc.body) {
			t.Errorf("%s %s: %d %q", tc.method, tc.path, res.StatusCode, body)
		}
	}
}
