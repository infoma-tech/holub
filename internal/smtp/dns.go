package smtp

import (
	"context"
	"net"
	"strings"
)

// Resolver looks up the records that authentication needs.
type Resolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
	LookupAddr(ctx context.Context, addr string) ([]string, error)
}

// DNS resolves names as given. The resolver of package net would first try them
// within the search domains of resolv.conf, and in Kubernetes there are several.
type DNS struct {
	net.Resolver
}

func absolute(name string) string {
	return strings.TrimSuffix(name, ".") + "."
}

func (d *DNS) LookupTXT(ctx context.Context, name string) ([]string, error) {
	return d.Resolver.LookupTXT(ctx, absolute(name))
}

func (d *DNS) LookupMX(ctx context.Context, name string) ([]*net.MX, error) {
	return d.Resolver.LookupMX(ctx, absolute(name))
}

func (d *DNS) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return d.Resolver.LookupIPAddr(ctx, absolute(host))
}
