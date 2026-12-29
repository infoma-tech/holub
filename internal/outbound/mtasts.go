package outbound

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/infoma-tech/interceptor/internal/address"
	"github.com/infoma-tech/interceptor/internal/store"
)

// policy is an MTA-STS policy (RFC 8461). With it a domain can ask that its mail
// is sent only to certain hosts and only with a verified certificate. A nil
// policy asks for nothing.
type policy struct {
	mode   string // enforce, testing or none
	mx     []string
	maxAge time.Duration
}

func (p *policy) enforced() bool { return p != nil && p.mode == "enforce" }

// allows tells whether a mail server is in the policy. "*" stands for exactly
// one label.
func (p *policy) allows(host string) bool {
	return slices.ContainsFunc(p.mx, func(pattern string) bool {
		if suffix, ok := strings.CutPrefix(pattern, "*."); ok {
			_, parent, _ := strings.Cut(host, ".")
			return parent == suffix
		}
		return host == pattern
	})
}

// lookupPolicy returns the policy of a domain. An attacker can suppress the DNS
// record or the page, so a stored policy counts until it expires.
func (s *Sender) lookupPolicy(ctx context.Context, domain string) *policy {
	stored, err := s.Store.STSPolicy(ctx, domain)
	if err != nil {
		s.Log.Error("read mta-sts policy", "domain", domain, "err", err)
	}
	id := s.policyID(ctx, domain)
	if id != "" && (stored == nil || stored.ID != id) {
		text, err := s.fetchPolicy(ctx, domain)
		if err == nil {
			var p *policy
			if p, err = parsePolicy(text); err == nil {
				stored = &store.STSPolicy{ID: id, Text: text, ExpiresAt: time.Now().Add(p.maxAge)}
				if err := s.Store.SaveSTSPolicy(ctx, domain, *stored); err != nil {
					s.Log.Error("save mta-sts policy", "domain", domain, "err", err)
				}
			}
		}
		if err != nil {
			s.Log.Info("fetch mta-sts policy", "domain", domain, "err", err)
		}
	}
	if stored == nil {
		return nil
	}
	p, err := parsePolicy(stored.Text)
	if err != nil {
		return nil
	}
	return p
}

// policyID reads the DNS record that announces a policy and changes with it.
func (s *Sender) policyID(ctx context.Context, domain string) string {
	records, err := s.Resolver.LookupTXT(ctx, "_mta-sts."+domain)
	if err != nil {
		return ""
	}
	id := ""
	for _, r := range records {
		fields := strings.Split(r, ";")
		if strings.TrimSpace(fields[0]) != "v=STSv1" {
			continue
		}
		if id != "" {
			return "" // more than one record counts as none
		}
		for _, f := range fields[1:] {
			if k, v, _ := strings.Cut(f, "="); strings.TrimSpace(k) == "id" {
				id = strings.TrimSpace(v)
			}
		}
	}
	return id
}

func (s *Sender) fetchPolicy(ctx context.Context, domain string) (string, error) {
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		return s.dial(ctx, host, port)
	}}
	client := http.Client{Transport: transport, Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("redirects are not allowed")
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://mta-sts."+domain+"/.well-known/mta-sts.txt", nil)
	if err != nil {
		return "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	if kind, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); res.StatusCode != http.StatusOK || kind != "text/plain" {
		return "", fmt.Errorf("got %s with type %q", res.Status, kind)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	return string(b), err
}

func parsePolicy(text string) (*policy, error) {
	p := &policy{maxAge: -1}
	version := ""
	for line := range strings.Lines(text) {
		key, value, _ := strings.Cut(line, ":")
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(key) {
		case "version":
			version = value
		case "mode":
			p.mode = value
		case "max_age":
			n, err := strconv.ParseUint(value, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("max_age: %w", err)
			}
			p.maxAge = time.Duration(min(n, 31557600)) * time.Second // a year is the most that is allowed
		case "mx":
			wildcard := ""
			if rest, ok := strings.CutPrefix(value, "*."); ok {
				wildcard, value = "*.", rest
			}
			host, err := address.ParseDomain(value)
			if err != nil {
				return nil, fmt.Errorf("mx: %w", err)
			}
			p.mx = append(p.mx, wildcard+host)
		}
	}
	switch {
	case version != "STSv1":
		return nil, fmt.Errorf("unknown version %q", version)
	case p.mode != "enforce" && p.mode != "testing" && p.mode != "none":
		return nil, fmt.Errorf("unknown mode %q", p.mode)
	case p.maxAge < 0:
		return nil, errors.New("no max_age")
	case len(p.mx) == 0 && p.mode != "none":
		return nil, errors.New("no mx")
	}
	return p, nil
}
