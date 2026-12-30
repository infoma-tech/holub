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

	"github.com/infoma-tech/holub/internal/config"
	"github.com/infoma-tech/holub/internal/imap"
	"github.com/infoma-tech/holub/internal/journal"
	"github.com/infoma-tech/holub/internal/outbound"
	"github.com/infoma-tech/holub/internal/smtp"
	"github.com/infoma-tech/holub/internal/store"
	"github.com/infoma-tech/holub/internal/web"
)

const (
	maxConnections = 500 // for each SMTP port
	// maxClients is higher, because mail programs keep several connections open.
	maxClients = 5000
	// drainTime is how long connections may finish after a stop signal. It is
	// below the 30 seconds that Kubernetes allows.
	drainTime = 20 * time.Second
)

// service is something that listens on a port.
type service struct {
	name, addr string
	tls        *tls.Config // nil for a plain listener
	limit      int
	serve      func(net.Listener) error
	stop       func(context.Context) error
}

func serve(ctx context.Context, c config.Config, st *store.Store) error {
	recent := journal.New()
	log := slog.New(recent.Handler(slog.NewJSONHandler(os.Stderr, nil)))

	// Messages cut off by a crash were never acknowledged, so start empty.
	temp := filepath.Join(c.DataDir, "tmp")
	if err := os.RemoveAll(temp); err != nil {
		return err
	}
	if err := os.Mkdir(temp, 0o700); err != nil {
		return err
	}

	resolver := new(smtp.DNS)
	queue := outbound.NewQueue(st, log, outbound.NewSender(c.Hostname, st, resolver, log))
	inbound := &smtp.Inbound{Hostname: c.Hostname, Store: st, Resolver: resolver, Log: log, TempDir: temp}
	submission := &smtp.Submission{Hostname: c.Hostname, Store: st, Log: log, TempDir: temp, Queued: queue.Wake}
	pages := (&web.Handler{Config: c, Store: st, Log: log, Journal: recent, Submission: submission}).Server()
	// Every open page keeps a connection, like a mail program.
	services := []service{{name: "http", addr: c.HTTP.Listen, limit: maxClients, serve: pages.Serve, stop: pages.Shutdown}}

	if c.TLS.Cert != "" {
		cert, err := loadCertificate(c.TLS.Cert, c.TLS.Key, log)
		if err != nil {
			return fmt.Errorf("tls: %w", err)
		}
		inbound.TLS = cert.config()
		submission.TLS = cert.config()
		implicit, startTLS := submission.Server(), submission.Server()
		mail := (&imap.Server{Store: st, Log: log}).New()
		services = append(services,
			service{"submission", c.Submission.Listen, cert.config(), maxConnections, implicit.Serve, implicit.Shutdown},
			service{"submission with STARTTLS", c.Submission.StartTLS, nil, maxConnections, startTLS.Serve, startTLS.Shutdown},
			service{"imap", c.IMAP.Listen, cert.config(), maxClients, mail.Serve, func(context.Context) error { return mail.Close() }})
	} else {
		log.Warn("no TLS certificate: mail will arrive unencrypted, and mail programs cannot log in")
	}
	in := inbound.Server()
	services = append(services, service{"smtp", c.SMTP.Listen, nil, maxConnections, in.Serve, in.Shutdown})

	var listeners []net.Listener
	for _, s := range services {
		ln, err := net.Listen("tcp", s.addr)
		if err != nil {
			for _, open := range listeners {
				_ = open.Close()
			}
			return fmt.Errorf("%s: %w", s.name, err)
		}
		log.Info("listening", "for", s.name, "addr", ln.Addr().String())
		ln = netutil.LimitListener(ln, s.limit)
		if s.tls != nil {
			ln = tls.NewListener(ln, s.tls)
		}
		listeners = append(listeners, ln)
	}

	ctx, stopAll := context.WithCancel(ctx)
	defer stopAll()
	drained, stopDrain := context.WithCancel(context.Background())
	defer stopDrain()
	failed := make(chan error, len(services)+1)
	for i, s := range services {
		go func() {
			if err := s.serve(listeners[i]); ctx.Err() == nil {
				failed <- fmt.Errorf("%s stopped: %w", s.name, err)
			}
		}()
	}
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		if err := queue.Run(ctx, drained); err != nil && ctx.Err() == nil {
			failed <- fmt.Errorf("queue: %w", err)
		}
	}()

	var result error
	select {
	case result = <-failed:
	case <-ctx.Done():
	}
	log.Info("stopping")
	stopAll()
	timer := time.AfterFunc(drainTime, stopDrain)
	defer timer.Stop()
	done := make(chan error, len(services))
	for _, s := range services {
		go func() { done <- s.stop(drained) }()
	}
	for range services {
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) && result == nil {
			result = err
		}
	}
	<-sent
	return result
}
