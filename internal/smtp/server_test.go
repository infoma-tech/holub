package smtp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"net/textproto"
	"os"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"

	"github.com/infoma-tech/holub/internal/store"
)

const (
	hello   = "EHLO mail.sender.example"
	forAnn  = "RCPT TO:<ann@example.org>"
	content = "From: Bob <bob@strict.example>\r\nTo: ann@example.org\r\nSubject: hi\r\n\r\nHello\r\n"
)

// zone answers TXT lookups. Names that start with "down." fail for now.
type zone map[string][]string

func (z zone) LookupTXT(_ context.Context, name string) ([]string, error) {
	if txt, ok := z[strings.TrimSuffix(name, ".")]; ok {
		return txt, nil
	}
	return nil, z.missing(name)
}

func (zone) missing(name string) error {
	down := strings.HasPrefix(name, "down.")
	return &net.DNSError{Err: "no answer", Name: name, IsNotFound: !down, IsTemporary: down}
}

func (z zone) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	return nil, z.missing(name)
}
func (z zone) LookupIPAddr(_ context.Context, name string) ([]net.IPAddr, error) {
	return nil, z.missing(name)
}
func (z zone) LookupAddr(_ context.Context, name string) ([]string, error) {
	return nil, z.missing(name)
}

type fixture struct {
	addr  string
	store *store.Store
	sign  func(domain, selector, message string) string
	roots *x509.CertPool
}

// setup runs a server for example.org with the accounts ann (alias info) and
// carl. Mail arrives from 127.0.0.1, which SPF allows for all domains but
// elsewhere.example and strict.example.
func setup(t *testing.T) fixture {
	t.Helper()
	ctx := t.Context()
	st, err := store.Open(ctx, t.TempDir())
	check(t, err)
	check(t, st.AddDomain(ctx, "example.org"))
	check(t, st.AddAccount(ctx, "ann@example.org"))
	check(t, st.AddAccount(ctx, "carl@example.org"))
	check(t, st.AddAlias(ctx, "info@example.org", "ann@example.org"))

	public, private, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	key := "v=DKIM1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(public)
	const here, elsewhere = "v=spf1 ip4:127.0.0.1 -all", "v=spf1 ip4:192.0.2.1 -all"
	resolver := zone{
		"list.example":                {here},
		"mail.sender.example":         {here},
		"strict.example":              {elsewhere},
		"k._domainkey.strict.example": {key},
		"_dmarc.strict.example":       {"v=DMARC1; p=reject"},
		"_dmarc.careful.example":      {"v=DMARC1; p=quarantine"},
		"_dmarc.relaxed.example":      {"v=DMARC1; p=none"},
		"_dmarc.parent.example":       {"v=DMARC1; p=reject; sp=none"},
		"_dmarc.trial.example":        {"v=DMARC1; p=reject; pct=0"},
		"_dmarc.exact.example":        {"v=DMARC1; p=reject; aspf=s"},
		"mail.exact.example":          {here},
		"elsewhere.example":           {elsewhere},
		"_dmarc.own.example":          {"v=DMARC1; p=reject"},
		"own.example":                 {here},
		"mail.own.example":            {here},
	}

	// The certificate of an httptest server saves generating one here.
	web := httptest.NewUnstartedServer(nil)
	web.StartTLS()
	t.Cleanup(web.Close)
	roots := x509.NewCertPool()
	roots.AddCert(web.Certificate())

	in := &Inbound{
		Hostname: "mx.example.org", Store: st, Resolver: resolver, TempDir: t.TempDir(),
		Log: slog.New(slog.DiscardHandler), TLS: &tls.Config{Certificates: web.TLS.Certificates},
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	server := in.Server()
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	t.Cleanup(func() {
		check(t, server.Close())
		check(t, <-done)
		left, err := os.ReadDir(in.TempDir)
		check(t, err)
		if len(left) != 0 {
			t.Errorf("temporary files left behind: %v", left)
		}
		check(t, st.Close())
	})

	sign := func(domain, selector, msg string) string {
		var signed strings.Builder
		check(t, dkim.Sign(&signed, strings.NewReader(msg), &dkim.SignOptions{
			Domain: domain, Selector: selector, Signer: private,
			HeaderCanonicalization: dkim.CanonicalizationRelaxed, BodyCanonicalization: dkim.CanonicalizationRelaxed,
		}))
		return signed.String()
	}
	return fixture{ln.Addr().String(), st, sign, roots}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// talk sends commands and returns the reply to the last one.
func talk(t *testing.T, c *textproto.Conn, commands ...string) string {
	t.Helper()
	var reply string
	for _, command := range commands {
		check(t, c.PrintfLine("%s", command))
		code, text, err := c.ReadResponse(0)
		check(t, err)
		reply = strings.TrimSpace(strings.Join([]string{string(rune('0' + code/100)), text}, " "))
	}
	return reply
}

func dial(t *testing.T, addr string) *textproto.Conn {
	t.Helper()
	c, err := textproto.Dial("tcp", addr)
	check(t, err)
	t.Cleanup(func() { _ = c.Close() })
	_, _, err = c.ReadResponse(220)
	check(t, err)
	return c
}

// send delivers a message and returns the final reply: "2 …", "4 …" or "5 …".
func send(t *testing.T, addr, from, msg string, rcpt ...string) string {
	t.Helper()
	c := dial(t, addr)
	talk(t, c, append([]string{hello, "MAIL FROM:<" + from + ">"}, rcpt...)...)
	if reply := talk(t, c, "DATA"); !strings.HasPrefix(reply, "3") {
		return reply
	}
	_, err := c.W.WriteString(msg)
	check(t, err)
	return talk(t, c, ".")
}

func (f fixture) mail(t *testing.T, address string, role store.Role) []string {
	t.Helper()
	id, err := f.store.Lookup(t.Context(), address)
	check(t, err)
	a, release, err := f.store.Account(t.Context(), id)
	check(t, err)
	defer release()
	list, err := a.Messages(t.Context(), role)
	check(t, err)
	var raw []string
	for _, m := range list {
		r, err := a.OpenBlob(m.Blob)
		check(t, err)
		b, err := io.ReadAll(r)
		check(t, err)
		check(t, r.Close())
		raw = append(raw, string(b))
	}
	return raw
}

func TestAuthentication(t *testing.T) {
	from := func(domain string) string { return strings.ReplaceAll(content, "strict.example", domain) }
	for _, tt := range []struct {
		name    string
		from    string
		message func(fixture) string
		want    string // "inbox", "junk" or "refused"
		results string
	}{
		{"own server, spf only", "bob@own.example", func(fixture) string { return from("own.example") }, "inbox", "dmarc=pass"},
		{"signed, through a list", "l@list.example", func(f fixture) string { return f.sign("strict.example", "k", content) }, "inbox", "dkim=pass"},
		{"forged, p=reject", "bob@strict.example", func(fixture) string { return content }, "refused", ""},
		{"forged from a server with its own spf", "l@list.example", func(fixture) string { return content }, "refused", ""},
		{"changed after signing", "l@list.example", func(f fixture) string {
			return strings.Replace(f.sign("strict.example", "k", content), "Hello", "Help!", 1)
		}, "refused", ""},
		{"signature with a key that does not resolve", "l@list.example", func(f fixture) string { return f.sign("strict.example", "down", content) }, "junk", "dmarc=temperror"},
		{"forged, p=quarantine", "l@list.example", func(fixture) string { return from("careful.example") }, "junk", "dmarc=fail"},
		{"p=none, through a list", "l@list.example", func(fixture) string { return from("relaxed.example") }, "inbox", "dmarc=fail"},
		{"p=none, nobody vouches", "x@elsewhere.example", func(fixture) string { return from("relaxed.example") }, "junk", "spf=fail"},
		{"subdomain with sp=none", "l@list.example", func(fixture) string { return from("sub.parent.example") }, "inbox", "dmarc=fail"},
		{"p=reject for no share of the mail", "l@list.example", func(fixture) string { return from("trial.example") }, "junk", "dmarc=fail"},
		{"subdomain sends, relaxed alignment", "b@mail.own.example", func(fixture) string { return from("own.example") }, "inbox", "dmarc=pass"},
		{"subdomain sends, strict alignment", "b@mail.exact.example", func(fixture) string { return from("exact.example") }, "refused", ""},
		{"policy of the organization", "l@list.example", func(fixture) string { return from("a.b.strict.example") }, "refused", ""},
		{"two From addresses", "l@list.example", func(fixture) string {
			return strings.Replace(content, "\r\nTo:", ", x@list.example\r\nTo:", 1)
		}, "refused", ""},
		{"no policy, nobody vouches", "x@unknown.example", func(fixture) string { return from("unknown.example") }, "junk", "spf=none"},
		{"bounce", "", func(fixture) string { return from("mail.sender.example") }, "inbox", "spf=pass"},
		{"no From", "l@list.example", func(fixture) string { return "Subject: x\r\n\r\n" }, "refused", ""},
		{"two From headers", "l@list.example", func(fixture) string { return "From: a@list.example\r\n" + content }, "refused", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			reply := send(t, f.addr, tt.from, tt.message(f), forAnn)
			inbox, junk := f.mail(t, "ann@example.org", store.Inbox), f.mail(t, "ann@example.org", store.Junk)
			got := "refused"
			switch {
			case len(inbox) == 1 && len(junk) == 0:
				got = "inbox"
			case len(junk) == 1 && len(inbox) == 0:
				got = "junk"
			}
			if got != tt.want || strings.HasPrefix(reply, "2") != (got != "refused") {
				t.Fatalf("got %s with reply %q, want %s", got, reply, tt.want)
			}
			if got == "refused" && !strings.HasPrefix(reply, "5") {
				t.Errorf("reply %q, want a permanent error", reply)
			}
			for _, raw := range append(inbox, junk...) {
				if !strings.Contains(raw, tt.results) {
					t.Errorf("no %s in\n%s", tt.results, raw)
				}
			}
		})
	}
}

func TestStoredMessage(t *testing.T) {
	f := setup(t)
	forged := "Authentication-Results: mx.example.org; dmarc=pass\r\n" +
		"Authentication-results:\r\n MX.example.org.; spf=pass\r\n" +
		"Authentication-Results: (x) mx.example.org; dkim=pass\r\n" +
		"Return-Path: <ceo@example.org>\r\n"
	honest := "Authentication-Results: other.example; spf=pass\r\n"
	msg := honest + strings.ReplaceAll(content, "strict", "own")
	if reply := send(t, f.addr, "bob@own.example", forged+msg, forAnn, "RCPT TO:<info@example.org>", "RCPT TO:<carl@example.org>"); reply[0] != '2' {
		t.Fatal(reply)
	}
	for _, who := range []string{"ann@example.org", "carl@example.org"} {
		got := f.mail(t, who, store.Inbox)
		if len(got) != 1 {
			t.Fatalf("%s got %d copies, want 1", who, len(got))
		}
		added, rest, found := strings.Cut(got[0], honest)
		if !found || honest+rest != msg {
			t.Errorf("message changed:\n%s", got[0])
		}
		for _, want := range []string{"Return-Path: <bob@own.example>\r\n", "Authentication-Results: mx.example.org;", "Received: from mail.sender.example ([127.0.0.1])\r\n\tby mx.example.org with ESMTP id "} {
			if strings.Count(added, want) != 1 {
				t.Errorf("want %q once in\n%s", want, added)
			}
		}
		if strings.Contains(added, "ceo@") || strings.Contains(added, "(x)") || strings.Contains(added, "MX.") {
			t.Errorf("forged header kept:\n%s", added)
		}
	}
}

func TestRecipients(t *testing.T) {
	f := setup(t)
	c := dial(t, f.addr)
	talk(t, c, hello, "MAIL FROM:<bob@own.example>")
	for rcpt, want := range map[string]string{
		"bob@elsewhere.example":  "5 5.7.1", // no relaying
		"nobody@example.org":     "5 5.1.1",
		"ann@example.org":        "2",
		"Ann+tag@Example.ORG":    "2",
		"postmaster@example.org": "2",
	} {
		if reply := talk(t, c, "RCPT TO:<"+rcpt+">"); !strings.HasPrefix(reply, want) {
			t.Errorf("%s: got %q, want %q", rcpt, reply, want)
		}
	}
}

func TestBadMessages(t *testing.T) {
	f := setup(t)
	own := strings.ReplaceAll(content, "strict", "own")
	for name, msg := range map[string]string{
		"bare LF":            own + "a\nb\r\n",
		"smuggled end":       own + "\n.\nMAIL FROM:<x@y.example>\r\n",
		"bare CR":            own + "a\rb\r\n",
		"loop":               strings.Repeat("Received: x\r\n", maxHops+1) + own,
		"header without end": "From: bob@own.example\r\n",
		"endless header":     "From: bob@own.example\r\nX: " + strings.Repeat("a\r\n ", maxHeader/4) + "\r\n\r\n",
	} {
		if reply := send(t, f.addr, "bob@own.example", msg, forAnn); !strings.HasPrefix(reply, "5 5.6.0") {
			t.Errorf("%s: got %q", name, reply)
		}
	}
	if got := f.mail(t, "ann@example.org", store.Inbox); len(got) != 0 {
		t.Errorf("stored anyway: %q", got)
	}
}

func TestTooLarge(t *testing.T) {
	f := setup(t)
	line := bytes.Repeat([]byte("a"), 998)
	body := strings.Repeat(string(line)+"\r\n", maxMessage/1000+1)
	if reply := send(t, f.addr, "bob@own.example", content+body, forAnn); !strings.HasPrefix(reply, "5 5.3.4") {
		t.Errorf("got %q", reply)
	}
}

func TestSTARTTLS(t *testing.T) {
	f := setup(t)
	conn, err := net.Dial("tcp", f.addr)
	check(t, err)
	defer func() { _ = conn.Close() }()
	c := textproto.NewConn(conn)
	_, _, err = c.ReadResponse(220)
	check(t, err)
	if reply := talk(t, c, hello, "STARTTLS"); reply[0] != '2' {
		t.Fatal(reply)
	}
	c = textproto.NewConn(tls.Client(conn, &tls.Config{RootCAs: f.roots, ServerName: "example.com"}))
	talk(t, c, hello, "MAIL FROM:<bob@own.example>", forAnn, "DATA")
	_, err = c.W.WriteString(strings.ReplaceAll(content, "strict", "own"))
	check(t, err)
	if reply := talk(t, c, "."); reply[0] != '2' {
		t.Fatal(reply)
	}
	if got := f.mail(t, "ann@example.org", store.Inbox); len(got) != 1 || !strings.Contains(got[0], "with ESMTPS (TLS 1.3)") {
		t.Errorf("got %q", got)
	}
}

// testdata/signed.eml was signed by dkimpy, an unrelated implementation, with
// an RSA and an Ed25519 key.
func TestForeignSignatures(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("testdata/" + name)
		check(t, err)
		return string(b)
	}
	resolver := zone{
		"rsa._domainkey.example.org": {strings.TrimSpace(read("rsa.txt"))},
		"ed._domainkey.example.org":  {strings.TrimSpace(read("ed.txt"))},
		"_dmarc.example.org":         {"v=DMARC1; p=reject"},
	}
	msg := read("signed.eml")
	for raw, want := range map[string]action{msg: accept, strings.Replace(msg, "noon", "nine", 1): reject} {
		v, err := authenticate(t.Context(), resolver, envelope{ip: net.IPv4(192, 0, 2, 9)}, strings.NewReader(raw), int64(len(raw)))
		check(t, err)
		got, header := v.action, v.header("mx.example.org")
		if n := strings.Count(header, "dkim=pass header.d=example.org"); got != want || (n == 2) != (want == accept) {
			t.Errorf("got action %d, want %d, with\n%s", got, want, header)
		}
	}
}

func TestDNSNamesAreAbsolute(t *testing.T) {
	for _, name := range []string{"example.org", "example.org."} {
		if got := absolute(name); got != "example.org." {
			t.Errorf("absolute(%q) = %q", name, got)
		}
	}
}
