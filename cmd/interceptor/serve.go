package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/net/netutil"

	"github.com/infoma-tech/interceptor/internal/config"
	"github.com/infoma-tech/interceptor/internal/smtp"
	"github.com/infoma-tech/interceptor/internal/store"
)

const (
	maxConnections = 500
	// drainTime is how long connections may finish after a stop signal. It is
	// below the 30 seconds that Kubernetes allows.
	drainTime = 20 * time.Second
)

func serve(ctx context.Context, c config.Config, st *store.Store) error {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	// Messages cut off by a crash were never acknowledged, so start empty.
	temp := filepath.Join(c.DataDir, "tmp")
	if err := os.RemoveAll(temp); err != nil {
		return err
	}
	if err := os.Mkdir(temp, 0o700); err != nil {
		return err
	}

	in := &smtp.Inbound{Hostname: c.Hostname, Store: st, Resolver: new(smtp.DNS), Log: log, TempDir: temp}
	if c.TLS.Cert != "" {
		cert, err := tls.LoadX509KeyPair(c.TLS.Cert, c.TLS.Key)
		if err != nil {
			return fmt.Errorf("tls: %w", err)
		}
		in.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	} else {
		log.Warn("no TLS certificate, mail will arrive unencrypted")
	}

	ln, err := net.Listen("tcp", c.SMTP.Listen)
	if err != nil {
		return err
	}
	server := in.Server()
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(netutil.LimitListener(ln, maxConnections)) }()
	log.Info("listening for mail", "addr", ln.Addr().String())

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	log.Info("stopping")
	drain, cancel := context.WithTimeout(context.Background(), drainTime)
	defer cancel()
	if err := server.Shutdown(drain); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}
