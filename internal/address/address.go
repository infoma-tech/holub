// Package address parses mail addresses and domain names into one canonical
// form, so that equal ones compare equal.
package address

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"golang.org/x/net/idna"
)

var ErrInvalid = errors.New("invalid address")

// Address is a mail address. The zero value is the empty sender of a bounce.
type Address struct {
	Local  string // as written
	Domain string // lower case, in ASCII
}

func (a Address) String() string {
	if a == (Address{}) {
		return ""
	}
	return a.Local + "@" + a.Domain
}

// Parse reads local@domain. It takes any local part that needs no quotes, also
// one with misplaced dots, which exist in practice. Quoted and non-ASCII local
// parts are not supported.
func Parse(s string) (Address, error) {
	at := strings.LastIndexByte(s, '@')
	if at < 1 || at > 64 {
		return Address{}, fmt.Errorf("%w: %q", ErrInvalid, s)
	}
	local := s[:at]
	for _, c := range []byte(local) {
		if c <= ' ' || c > '~' || strings.IndexByte(`"(),:;<>@[\]`, c) >= 0 {
			return Address{}, fmt.Errorf("%w: %q", ErrInvalid, s)
		}
	}
	domain, err := ParseDomain(s[at+1:])
	if err != nil {
		return Address{}, err
	}
	return Address{local, domain}, nil
}

// ParseDomain returns a domain name in lower-case ASCII without a final dot.
func ParseDomain(s string) (string, error) {
	domain, err := idna.Lookup.ToASCII(strings.TrimSuffix(s, "."))
	if err != nil || domain == "" || len(domain) > 253 {
		return "", fmt.Errorf("%w: domain %q", ErrInvalid, s)
	}
	for label := range strings.SplitSeq(domain, ".") {
		if label == "" || len(label) > 63 {
			return "", fmt.Errorf("%w: domain %q", ErrInvalid, s)
		}
	}
	if _, err := netip.ParseAddr(domain); err == nil {
		return "", fmt.Errorf("%w: %q is an IP address, not a domain", ErrInvalid, s)
	}
	return domain, nil
}
