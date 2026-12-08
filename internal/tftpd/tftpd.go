// Package tftpd serves the data directory over TFTP, read only.
package tftpd

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"

	"github.com/pin/tftp/v3"

	"github.com/the-maldridge/bootme/internal/boot"
)

// maxBlockSize fits a block in an Ethernet frame without fragmenting.
const maxBlockSize = 1468

func readHandler(root *os.Root, log *slog.Logger) func(string, io.ReaderFrom) error {
	return func(name string, rf io.ReaderFrom) (err error) {
		start := time.Now()
		var n int64
		l := log.With("file", name)
		if t, ok := rf.(tftp.OutgoingTransfer); ok {
			addr := t.RemoteAddr()
			l = l.With("client", addr.IP)
		}
		defer func() {
			switch {
			case err == nil:
				l.Info("tftp transfer", "bytes", n, "duration", time.Since(start))
			case name == "autoexec.ipxe" && errors.Is(err, fs.ErrNotExist):
				// iPXE asks for this optional script on its own.
				l.Debug("tftp optional file absent")
			case strings.Contains(err.Error(), "code=8"):
				// UEFI firmware asks for the size, aborts, then asks again.
				l.Info("tftp client ended option negotiation", "error", err)
			default:
				l.Warn("tftp transfer failed", "bytes", n, "error", err)
			}
		}()

		f, err := root.Open(boot.DataPath(strings.ReplaceAll(name, `\`, "/")))
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("not a regular file")
		}
		// *os.File is seekable, so the library answers tsize itself.
		n, err = rf.ReadFrom(f)
		return err
	}
}

// Listen opens the TFTP socket.
func Listen(addr string) (*net.UDPConn, error) {
	a, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return nil, err
	}
	if a.IP == nil {
		a.IP = net.IPv4zero
	}
	return net.ListenUDP("udp4", a)
}

// Serve answers on conn until ctx is done.
func Serve(ctx context.Context, conn *net.UDPConn, root *os.Root, log *slog.Logger) error {
	s := tftp.NewServer(readHandler(root, log), nil)
	s.SetBlockSize(maxBlockSize)
	errs := make(chan error, 1)
	go func() { errs <- s.Serve(conn) }()
	select {
	case <-ctx.Done():
		s.Shutdown()
		return nil
	case err := <-errs:
		return err
	}
}
