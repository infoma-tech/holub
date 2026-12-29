package main

import (
	"bytes"
	"context"
	"net/netip"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"

	"github.com/infoma-tech/holub/internal/config"
	"github.com/infoma-tech/holub/internal/store"
)

// The printed DNS records must verify what the stored keys sign.
func TestDNSRecordsMatchKeys(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := admin(ctx, &out, st, args); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	run("domain", "add", "example.org")
	run("account", "add", "ann@example.org")
	run("alias", "add", "info@example.org", "ann@example.org")
	if got := run("alias", "list"); got != "info@example.org -> ann@example.org\n" {
		t.Errorf("alias list: got %q", got)
	}

	run("password", "add", "info@example.org", "phone")
	if got := run("password", "list", "ann@example.org"); got != "phone\n" {
		t.Errorf("password list: got %q", got)
	}
	run("password", "remove", "ann@example.org", "phone")

	c := config.Config{Hostname: "mx.example.org", PublicIPs: []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")}}
	var out bytes.Buffer
	if err := printDNS(ctx, &out, c, st, "Example.org."); err != nil {
		t.Fatal(err)
	}
	txt := map[string]string{}
	for line := range strings.Lines(out.String()) {
		if name, value, ok := strings.Cut(line, ". IN TXT "); ok {
			txt[name] = strings.ReplaceAll(strings.Trim(strings.TrimSpace(value), `"`), `" "`, "")
		}
	}
	if got := txt["example.org"]; got != "v=spf1 ip4:192.0.2.1 ip6:2001:db8::1 -all" {
		t.Errorf("spf: got %q", got)
	}
	for _, line := range []string{"mx.example.org. IN AAAA 2001:db8::1\n", "example.org. IN MX 10 mx.example.org.\n"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("no %q in\n%s", line, &out)
		}
	}

	c.TLS.Cert, c.HTTP.Hostname = "tls.crt", "mail.example.org"
	out.Reset()
	if err := printDNS(ctx, &out, c, st, "example.org"); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"mta-sts.example.org. IN CNAME mail.example.org.\n", "_jmap._tcp.example.org. IN SRV 0 1 443 mail.example.org.\n", "_imaps._tcp.example.org. IN SRV 0 1 993 mx.example.org.\n"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("no %q in\n%s", line, &out)
		}
	}

	keys, err := st.DKIMKeys(ctx, "example.org")
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 {
		t.Fatalf("got %d keys, want 2", len(keys))
	}
	for _, k := range keys {
		var signed bytes.Buffer
		msg := "From: ann@example.org\r\n\r\nHello\r\n"
		if err := dkim.Sign(&signed, strings.NewReader(msg), &dkim.SignOptions{Domain: "example.org", Selector: k.Selector, Signer: k.Private}); err != nil {
			t.Fatal(err)
		}
		results, err := dkim.VerifyWithOptions(&signed, &dkim.VerifyOptions{LookupTXT: func(name string) ([]string, error) { return []string{txt[name]}, nil }})
		if err != nil || len(results) != 1 || results[0].Err != nil {
			t.Errorf("%s: %v, %v", k.Selector, results, err)
		}
	}
}

func TestWebAccess(t *testing.T) {
	st, err := store.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	var out strings.Builder
	for _, args := range []string{"domain add example.org", "account add ann@example.org", "account grant ann@example.org", "account password ann@example.org"} {
		if err := admin(t.Context(), &out, st, strings.Fields(args)); err != nil {
			t.Fatalf("%s: %v", args, err)
		}
	}
	password := strings.TrimSpace(out.String())
	id, err := st.WebLogin(t.Context(), "ann@example.org", password)
	if err != nil {
		t.Fatalf("login with %q: %v", password, err)
	}
	if u, err := st.User(t.Context(), id); err != nil || !u.Admin {
		t.Errorf("user: %+v, %v", u, err)
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"domain"}, {"domain", "add"}, {"alias", "add", "a@example.org"}, {"nothing", "here"}} {
		if err := admin(context.Background(), nil, nil, args); err != errUsage {
			t.Errorf("%q: got %v, want usage", args, err)
		}
	}
}
