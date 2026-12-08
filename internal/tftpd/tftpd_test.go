package tftpd

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/pin/tftp/v3"
)

func TestServe(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	content := bytes.Repeat([]byte("bootme"), 10000)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(data, "sub"), 0o755))
	must(os.WriteFile(filepath.Join(data, "sub", "ipxe.efi"), content, 0o644))
	must(os.WriteFile(filepath.Join(dir, "secret"), []byte("no"), 0o644))
	must(os.Symlink("../secret", filepath.Join(data, "escape")))

	root, err := os.OpenRoot(data)
	must(err)
	defer root.Close()
	conn, err := Listen("127.0.0.1:0")
	must(err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, conn, root, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	defer func() {
		cancel()
		must(<-done)
	}()

	c, err := tftp.NewClient(conn.LocalAddr().String())
	must(err)
	c.RequestTSize(true)
	c.SetBlockSize(1468)

	for _, name := range []string{"sub/ipxe.efi", "/sub/ipxe.efi", `\sub\ipxe.efi`} {
		wt, err := c.Receive(name, "octet")
		must(err)
		if n, ok := wt.(tftp.IncomingTransfer).Size(); !ok || n != int64(len(content)) {
			t.Errorf("%s: tsize %d %v", name, n, ok)
		}
		var got bytes.Buffer
		_, err = wt.WriteTo(&got)
		must(err)
		if !bytes.Equal(got.Bytes(), content) {
			t.Errorf("%s: content differs", name)
		}
	}
	for _, name := range []string{"../secret", `..\secret`, "escape", "sub", "missing"} {
		wt, err := c.Receive(name, "octet")
		if err == nil {
			var got bytes.Buffer
			if _, err = wt.WriteTo(&got); err == nil {
				t.Errorf("%s: served %q", name, got.String())
			}
		}
	}
	rf, err := c.Send("upload", "octet")
	if err == nil {
		_, err = rf.ReadFrom(bytes.NewReader(content))
	}
	if err == nil {
		t.Error("write accepted")
	}
	if _, err := os.Stat(filepath.Join(data, "upload")); err == nil {
		t.Error("upload created a file")
	}
}
