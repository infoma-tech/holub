package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/infoma-tech/holub/internal/config"
	"github.com/infoma-tech/holub/internal/discovery"
	"github.com/infoma-tech/holub/internal/store"
)

// printDNS writes the records for a domain in zone file format.
func printDNS(ctx context.Context, w io.Writer, c config.Config, st *store.Store, name string) error {
	r, err := discovery.DNSRecords(ctx, c, st, name)
	if err != nil {
		return err
	}
	var b strings.Builder
	write := func(comment string, list []discovery.Record) {
		if len(list) > 0 {
			b.WriteString(comment)
		}
		for _, r := range list {
			fmt.Fprintf(&b, "%s. IN %s %s\n", r.Name, r.Type, r.Value)
		}
	}
	write(fmt.Sprintf("; The server. Ask the owner of each address to point its reverse DNS to %s.\n", c.Hostname), r.Server)
	write("\n; Mail for the domain.\n", r.Mail)
	write("\n; Mail programs find their settings, and other servers insist on TLS. Route\n; HTTPS for the first two names to the http port, with valid certificates.\n", r.Discovery)
	_, err = io.WriteString(w, b.String())
	return err
}
