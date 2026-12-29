package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/infoma-tech/interceptor/internal/address"
	"github.com/infoma-tech/interceptor/internal/config"
	"github.com/infoma-tech/interceptor/internal/discovery"
	"github.com/infoma-tech/interceptor/internal/smtp"
	"github.com/infoma-tech/interceptor/internal/store"
)

// printDNS writes the records for a domain in zone file format.
func printDNS(ctx context.Context, w io.Writer, c config.Config, st *store.Store, name string) error {
	domain, err := address.ParseDomain(name)
	if err != nil {
		return err
	}
	keys, err := st.DKIMKeys(ctx, domain)
	if err != nil {
		return err
	}

	var b strings.Builder
	record := func(name, typ, value string) { fmt.Fprintf(&b, "%s. IN %s %s\n", name, typ, value) }

	spf := "v=spf1"
	fmt.Fprintf(&b, "; The server. Ask the owner of each address to point its reverse DNS to %s.\n", c.Hostname)
	for _, ip := range c.PublicIPs {
		if ip.Is4() {
			record(c.Hostname, "A", ip.String())
			spf += " ip4:" + ip.String()
		} else {
			record(c.Hostname, "AAAA", ip.String())
			spf += " ip6:" + ip.String()
		}
	}
	spf += " -all"
	record(c.Hostname, "TXT", quoteTXT(spf))

	fmt.Fprintf(&b, "\n; Mail for %s.\n", domain)
	record(domain, "MX", "10 "+c.Hostname+".")
	if domain != c.Hostname {
		record(domain, "TXT", quoteTXT(spf))
	}
	for _, k := range keys {
		txt, err := smtp.DKIMRecord(k.Private.Public())
		if err != nil {
			return fmt.Errorf("dkim key %s: %w", k.Selector, err)
		}
		record(k.Selector+"._domainkey."+domain, "TXT", quoteTXT(txt))
	}
	record("_dmarc."+domain, "TXT", quoteTXT("v=DMARC1; p=reject"))

	if c.TLS.Cert != "" {
		_, id := discovery.Policy(c.Hostname)
		fmt.Fprintf(&b, "\n; Mail programs find their settings, and other servers insist on TLS. Route\n; HTTPS for the first two names to the http port, with valid certificates.\n")
		record("mta-sts."+domain, "CNAME", c.Hostname+".")
		record("autoconfig."+domain, "CNAME", c.Hostname+".")
		record("_mta-sts."+domain, "TXT", quoteTXT("v=STSv1; id="+id))
		record("_imaps._tcp."+domain, "SRV", "0 1 993 "+c.Hostname+".")
		record("_submissions._tcp."+domain, "SRV", "0 1 465 "+c.Hostname+".")
	}

	_, err = io.WriteString(w, b.String())
	return err
}

// quoteTXT splits a value into the strings of at most 255 bytes that a TXT
// record consists of.
func quoteTXT(s string) string {
	var parts []string
	for len(s) > 255 {
		parts = append(parts, `"`+s[:255]+`"`)
		s = s[255:]
	}
	return strings.Join(append(parts, `"`+s+`"`), " ")
}
