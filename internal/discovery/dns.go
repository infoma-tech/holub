package discovery

import (
	"context"
	"fmt"
	"strings"

	"github.com/infoma-tech/holub/internal/address"
	"github.com/infoma-tech/holub/internal/config"
	"github.com/infoma-tech/holub/internal/smtp"
	"github.com/infoma-tech/holub/internal/store"
)

// Record is a DNS record to publish. Its value has the form of a zone file.
type Record struct {
	Name, Type, Value string
}

type Records struct {
	Server    []Record // the same for every domain
	Mail      []Record
	Discovery []Record // empty without a TLS certificate
}

// DNSRecords returns everything to publish for a domain.
func DNSRecords(ctx context.Context, c config.Config, st *store.Store, name string) (r Records, err error) {
	domain, err := address.ParseDomain(name)
	if err != nil {
		return r, err
	}
	keys, err := st.DKIMKeys(ctx, domain)
	if err != nil {
		return r, err
	}

	spf := "v=spf1"
	for _, ip := range c.PublicIPs {
		if ip.Is4() {
			r.Server = append(r.Server, Record{c.Hostname, "A", ip.String()})
			spf += " ip4:" + ip.String()
		} else {
			r.Server = append(r.Server, Record{c.Hostname, "AAAA", ip.String()})
			spf += " ip6:" + ip.String()
		}
	}
	spf += " -all"
	r.Server = append(r.Server, Record{c.Hostname, "TXT", quoteTXT(spf)})

	host := c.Hostname + "."
	r.Mail = append(r.Mail, Record{domain, "MX", "10 " + host})
	if domain != c.Hostname {
		r.Mail = append(r.Mail, Record{domain, "TXT", quoteTXT(spf)})
	}
	for _, k := range keys {
		txt, err := smtp.DKIMRecord(k.Private.Public())
		if err != nil {
			return r, fmt.Errorf("dkim key %s: %w", k.Selector, err)
		}
		r.Mail = append(r.Mail, Record{k.Selector + "._domainkey." + domain, "TXT", quoteTXT(txt)})
	}
	r.Mail = append(r.Mail, Record{"_dmarc." + domain, "TXT", quoteTXT("v=DMARC1; p=reject")})

	if c.TLS.Cert != "" {
		_, id := Policy(c.Hostname)
		web := c.HTTP.Hostname + "."
		r.Discovery = []Record{
			{"mta-sts." + domain, "CNAME", web},
			{"autoconfig." + domain, "CNAME", web},
			{"_mta-sts." + domain, "TXT", quoteTXT("v=STSv1; id=" + id)},
			{"_imaps._tcp." + domain, "SRV", "0 1 993 " + host},
			{"_submissions._tcp." + domain, "SRV", "0 1 465 " + host},
			{"_jmap._tcp." + domain, "SRV", "0 1 443 " + web},
		}
	}
	return r, nil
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
