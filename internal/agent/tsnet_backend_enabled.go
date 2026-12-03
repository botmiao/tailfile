//go:build tsnet

package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/tsnet"
)

const tsnetBuiltIn = true

type tsnetBackend struct {
	ts   *tsnet.Server
	ln   net.Listener
	lc   *local.Client
	http *http.Client
}

func startTsnet(cfg Config) (tailBackend, error) {
	key, source := resolveAuthKey(cfg)
	ts := &tsnet.Server{
		Hostname:  cfg.Hostname,
		Dir:       cfg.StateDir,
		AuthKey:   key,
		Ephemeral: cfg.Ephemeral,
		UserLogf:  log.Printf,
	}
	// The key is handed to tsnet and never written to the log.
	switch source {
	case "":
		log.Printf("tailfile: no auth key (TS_AUTHKEY, --authkey, or %s) — tsnet will print an interactive login URL on first run", filepath.Join(cfg.StateDir, AuthKeyFile))
	case "TS_AUTHKEY":
		log.Printf("tailfile: using auth key from TS_AUTHKEY (value not logged)")
	case "--authkey":
		log.Printf("tailfile: using auth key from --authkey (value not logged)")
	default:
		log.Printf("tailfile: using auth key from %s (value not logged)", filepath.Join(cfg.StateDir, AuthKeyFile))
	}
	ln, err := ts.Listen("tcp", fmt.Sprintf(":%d", cfg.Port))
	if err != nil {
		_ = ts.Close()
		return nil, fmt.Errorf("tsnet listen: %w", err)
	}
	lc, err := ts.LocalClient()
	if err != nil {
		ln.Close()
		_ = ts.Close()
		return nil, err
	}
	return &tsnetBackend{ts: ts, ln: ln, lc: lc, http: ts.HTTPClient()}, nil
}

func (b *tsnetBackend) Mode() string         { return netTsnet }
func (b *tsnetBackend) Local() *local.Client { return b.lc }
func (b *tsnetBackend) HTTP() *http.Client   { return b.http }
func (b *tsnetBackend) Close() error         { return b.ts.Close() }

func (b *tsnetBackend) Serve(ctx context.Context, h http.Handler) error {
	tail := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- tail.Serve(b.ln) }()
	select {
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = tail.Shutdown(shut)
		return nil
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
