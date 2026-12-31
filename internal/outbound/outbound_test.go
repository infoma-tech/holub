package outbound

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-msgauth/dkim"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	inbound "github.com/infoma-tech/holub/internal/smtp"
	"github.com/infoma-tech/holub/internal/store"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// remote is a mail server elsewhere. It refuses "nobody" for good and "busy" for
// now.
type remote struct {
	mu       sync.Mutex
	got      []received
	listener net.Listener
}

type received struct {
	helo, from string
	to         []string
	tls        bool
	data       string
}

type remoteSession struct {
	r    *remote
	conn *smtp.Conn
	m    received
}

func (s *remoteSession) Reset()        { s.m = received{} }
func (s *remoteSession) Logout() error { return nil }
func (s *remoteSession) Mail(from string, _ *smtp.MailOptions) error {
	_, secure := s.conn.TLSConnectionState()
	s.m = received{helo: s.conn.Hostname(), from: from, tls: secure}
	return nil
}
func (s *remoteSession) Rcpt(to string, _ *smtp.RcptOptions) error {
	switch {
	case strings.HasPrefix(to, "nobody"):
		return &smtp.SMTPError{Code: 550, Message: "no such user"}
	case strings.HasPrefix(to, "busy"):
		return &smtp.SMTPError{Code: 451, Message: "greylisted"}
	}
	s.m.to = append(s.m.to, to)
	return nil
}
func (s *remoteSession) Data(r io.Reader) error {
	b, err := io.ReadAll(r)
	s.m.data = string(b)
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	s.r.got = append(s.r.got, s.m)
	return err
}

func (r *remote) messages() []received {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]received(nil), r.got...)
}

func serve(t *testing.T, s *smtp.Server) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(func() { _ = s.Close() })
	return ln
}

func startRemote(t *testing.T, config *tls.Config) *remote {
	t.Helper()
	r := &remote{}
	s := smtp.NewServer(smtp.BackendFunc(func(c *smtp.Conn) (smtp.Session, error) { return &remoteSession{r: r, conn: c}, nil }))
	s.Domain = "mx.remote.example"
	s.TLSConfig = config
	s.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelInfo)
	r.listener = serve(t, s)
	return r
}

// names sends all mail for remote.example to this machine.
type names struct{ inbound.Resolver }

func (names) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	switch name {
	case "remote.example":
		return []*net.MX{{Host: "example.com.", Pref: 10}}, nil // the name in httptest's certificate
	case "null.example":
		return []*net.MX{{Host: "."}}, nil
	}
	return nil, &net.DNSError{IsNotFound: true}
}

func (names) LookupIPAddr(_ context.Context, name string) ([]net.IPAddr, error) {
	if name == "example.com" {
		return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}, nil
	}
	return nil, &net.DNSError{IsNotFound: true}
}

type fixture struct {
	store    *store.Store
	account  *store.Account
	password string
	submit   string // address of the submission port
	cert     *tls.Config
	roots    *x509.CertPool
	remote   *remote
	sender   *Sender
}

func setup(t *testing.T, remoteTLS bool) *fixture {
	t.Helper()
	ctx := t.Context()
	f := &fixture{}
	var err error
	f.store, err = store.Open(ctx, t.TempDir())
	check(t, err)
	t.Cleanup(func() { _ = f.store.Close() })
	check(t, f.store.AddDomain(ctx, "example.org"))
	check(t, f.store.AddAccount(ctx, "ann@example.org"))
	check(t, f.store.AddAccount(ctx, "ben@example.org"))
	f.password, err = f.store.AddPassword(ctx, "ann@example.org", "test")
	check(t, err)
	var release func()
	f.account, release, err = f.store.Account(ctx, 1)
	check(t, err)
	t.Cleanup(release)

	web := httptest.NewUnstartedServer(nil)
	web.StartTLS()
	t.Cleanup(web.Close)
	f.cert = &tls.Config{Certificates: web.TLS.Certificates}
	f.roots = x509.NewCertPool()
	f.roots.AddCert(web.Certificate())
	if remoteTLS {
		f.remote = startRemote(t, f.cert)
	} else {
		f.remote = startRemote(t, nil)
	}

	log := slog.New(slog.DiscardHandler)
	f.sender = NewSender("mx.example.org", f.store, names{}, log)
	_, f.sender.port, _ = net.SplitHostPort(f.remote.listener.Addr().String())
	f.sender.allowed = func(netip.Addr) bool { return true }
	f.sender.roots = f.roots
	f.sender.policy = func(context.Context, string) *policy { return nil }
	queue := NewQueue(f.store, log, f.sender)
	runCtx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = queue.Run(runCtx, context.Background()) }()
	t.Cleanup(func() { stop(); <-stopped })

	sub := &inbound.Submission{Hostname: "mx.example.org", Store: f.store, Log: log, TLS: f.cert, TempDir: t.TempDir(), Queued: queue.Wake}
	f.submit = serve(t, sub.Server()).Addr().String()
	return f
}

func (f *fixture) client(t *testing.T) *smtp.Client {
	t.Helper()
	c, err := smtp.DialStartTLS(f.submit, &tls.Config{ServerName: "example.com", RootCAs: f.roots})
	check(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func (f *fixture) send(t *testing.T, msg string, to ...string) {
	t.Helper()
	c := f.client(t)
	check(t, c.Auth(sasl.NewPlainClient("", "ann@example.org", f.password)))
	check(t, c.SendMail("ann@example.org", to, strings.NewReader(msg)))
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s", what)
		}
	}
}

func (f *fixture) raw(t *testing.T, a *store.Account, role store.Role) []string {
	t.Helper()
	list, err := a.Messages(t.Context(), role)
	check(t, err)
	var out []string
	for _, m := range list {
		file, err := a.OpenBlob(m.Blob)
		check(t, err)
		b, err := io.ReadAll(file)
		check(t, err)
		check(t, file.Close())
		out = append(out, string(b))
	}
	return out
}

const letter = "From: Ann <ann@example.org>\r\nTo: joe@remote.example\r\nBcc: secret@remote.example\r\nSubject: Lunch\r\nMessage-ID: <1@test>\r\n\r\nAt noon?\r\n"

func TestSend(t *testing.T) {
	f := setup(t, true)
	f.send(t, letter, "joe@remote.example", "secret@remote.example", "nobody@remote.example", "ben@example.org")
	eventually(t, "remote message", func() bool { return len(f.remote.messages()) == 1 })
	m := f.remote.messages()[0]
	if !m.tls || m.helo != "mx.example.org" || m.from != "ann@example.org" || len(m.to) != 2 {
		t.Errorf("got %+v", m)
	}
	if strings.Contains(m.data, "Bcc") || !strings.Contains(m.data, "\r\nDate: ") {
		t.Errorf("wrong header:\n%s", m.data)
	}

	keys, err := f.store.DKIMKeys(t.Context(), "example.org")
	check(t, err)
	public := map[string]string{}
	for _, k := range keys {
		txt, err := inbound.DKIMRecord(k.Private.Public())
		check(t, err)
		public[k.Selector+"._domainkey.example.org"] = txt
	}
	verify := func(raw string) (passed int) {
		results, err := dkim.VerifyWithOptions(strings.NewReader(raw), &dkim.VerifyOptions{LookupTXT: func(n string) ([]string, error) { return []string{public[n]}, nil }})
		check(t, err)
		for _, r := range results {
			if r.Err == nil {
				passed++
			}
		}
		return passed
	}
	if n := verify(m.data); n != 2 {
		t.Errorf("%d signatures pass, want 2", n)
	}
	if n := verify(strings.Replace(m.data, "Subject: Lunch", "Subject: Lunch\r\nSubject: Prize", 1)); n != 0 {
		t.Error("a second Subject keeps the signature valid")
	}

	sent := f.raw(t, f.account, store.Sent)
	if len(sent) != 1 || !strings.Contains(sent[0], "\r\nBcc: secret@") {
		t.Errorf("sent copy: %q", sent)
	}
	// The mail program uploads its own copy, which must not show up twice.
	_, uid, err := f.account.Append(t.Context(), "Sent", strings.NewReader(letter), nil, time.Now())
	check(t, err)
	if n := len(f.raw(t, f.account, store.Sent)); n != 1 || uid != 1 {
		t.Errorf("%d copies in Sent, uid %d", n, uid)
	}

	eventually(t, "bounce", func() bool { return len(f.raw(t, f.account, store.Inbox)) == 1 })
	if b := f.raw(t, f.account, store.Inbox)[0]; !strings.Contains(b, "nobody@remote.example") || !strings.Contains(b, "no such user") || strings.Contains(b, "joe@") {
		t.Errorf("bounce:\n%s", b)
	}
	history, err := f.store.Bounces(t.Context(), time.Unix(0, 0), 10)
	check(t, err)
	if len(history) != 1 || history[0].Recipient != "nobody@remote.example" || !strings.Contains(history[0].Reason, "no such user") {
		t.Errorf("history: %+v", history)
	}
	ben, release, err := f.store.Account(t.Context(), 2)
	check(t, err)
	defer release()
	eventually(t, "local message", func() bool { return len(f.raw(t, ben, store.Inbox)) == 1 })
	eventually(t, "empty queue", func() bool { _, waiting, err := f.account.NextDelivery(t.Context()); return err == nil && !waiting })
}

func TestTemporaryRefusalWaits(t *testing.T) {
	f := setup(t, false)
	f.send(t, letter, "busy@remote.example", "joe@remote.example")
	eventually(t, "message without TLS", func() bool { m := f.remote.messages(); return len(m) == 1 && !m[0].tls })
	eventually(t, "retry in 5 minutes", func() bool {
		at, waiting, err := f.account.NextDelivery(t.Context())
		in := time.Until(at)
		return err == nil && waiting && in > 4*time.Minute && in <= 5*time.Minute
	})
	if n := len(f.raw(t, f.account, store.Inbox)); n != 0 {
		t.Errorf("%d bounces", n)
	}
}

func TestSubmissionRefuses(t *testing.T) {
	f := setup(t, true)
	c := f.client(t)
	if c.Mail("ann@example.org", nil) == nil {
		t.Error("mail without a login")
	}
	if c.Auth(sasl.NewPlainClient("", "ann@example.org", "wrong")) == nil {
		t.Error("login with a wrong password")
	}
	check(t, c.Auth(sasl.NewPlainClient("", "ann@example.org", f.password)))
	if c.Mail("ben@example.org", nil) == nil {
		t.Error("envelope in another's name")
	}
	msg := strings.Replace(letter, "ann@", "ben@", 1)
	if err := c.SendMail("ann@example.org", []string{"joe@remote.example"}, strings.NewReader(msg)); err == nil {
		t.Error("From in another's name")
	}
	if c.Mail("ann@example.org", nil) != nil || c.Rcpt("typo@example.org", nil) == nil {
		t.Error("unknown local recipient")
	}
	// A login must not travel in the clear.
	plain, err := smtp.Dial(f.submit)
	check(t, err)
	defer func() { _ = plain.Close() }()
	if plain.Auth(sasl.NewPlainClient("", "ann@example.org", f.password)) == nil {
		t.Error("login without TLS")
	}
}

func TestPolicyIsEnforced(t *testing.T) {
	for name, tt := range map[string]struct {
		tls, trusted bool
		mx           string
		ok           bool
	}{
		"verified":            {true, true, "example.com", true},
		"unknown certificate": {true, false, "example.com", false},
		"no TLS":              {false, true, "example.com", false},
		"other host":          {true, true, "*.example.com", false},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, tt.tls)
			if !tt.trusted {
				f.sender.roots = x509.NewCertPool()
			}
			f.sender.policy = func(context.Context, string) *policy { return &policy{mode: "enforce", mx: []string{tt.mx}} }
			check(t, f.account.Submit(t.Context(), store.Submission{ID: "1", Copy: strings.NewReader(letter), Message: strings.NewReader(letter), Sender: "ann@example.org", Recipients: []string{"joe@remote.example"}}))
			list, err := f.account.ClaimDeliveries(t.Context(), time.Now(), lease)
			check(t, err)
			file, err := f.account.OpenBlob(list[0].Blob)
			check(t, err)
			defer func() { _ = file.Close() }()
			_, results := f.sender.send(t.Context(), list[0], file)
			err = results[0]
			if (err == nil) != tt.ok || permanent(err) || (len(f.remote.messages()) == 1) != tt.ok {
				t.Errorf("got %v", err)
			}
		})
	}
}

func TestMailServers(t *testing.T) {
	s := NewSender("mx.example.org", nil, names{}, nil)
	for domain, want := range map[string]string{"example.com": "example.com", "remote.example": "example.com", "null.example": "", "missing.example": ""} {
		hosts, err := s.mailServers(t.Context(), domain)
		if want == "" {
			if !permanent(err) {
				t.Errorf("%s: %v, %v", domain, hosts, err)
			}
		} else if err != nil || len(hosts) != 1 || hosts[0] != want {
			t.Errorf("%s: %v, %v", domain, hosts, err)
		}
	}
	if _, err := s.dial(t.Context(), "example.com", "25"); err == nil || !strings.Contains(err.Error(), "no public address") {
		t.Errorf("dialled this machine: %v", err)
	}
}

func TestParsePolicy(t *testing.T) {
	p, err := parsePolicy("version: STSv1\r\nmode: enforce\nmx: mail.example.com\r\nmx: *.example.net\nmax_age: 86400\n")
	check(t, err)
	for host, want := range map[string]bool{"mail.example.com": true, "a.example.net": true, "a.b.example.net": false, "example.net": false} {
		if p.allows(host) != want {
			t.Errorf("%s: want %v", host, want)
		}
	}
	for _, bad := range []string{"", "version: STSv1\nmode: enforce\nmax_age: 1\n", "version: STSv1\nmode: enforce\nmx: a.example\n", "version: STSv2\nmode: none\nmax_age: 1\n"} {
		if _, err := parsePolicy(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestBackoff(t *testing.T) {
	if backoff(1) != 5*time.Minute || backoff(2) != 10*time.Minute || backoff(50) != 8*time.Hour {
		t.Error(backoff(1), backoff(2), backoff(50))
	}
	if permanent(errors.New("x")) || !permanent(&smtp.SMTPError{Code: 550}) || permanent(&smtp.SMTPError{Code: 421}) {
		t.Error("permanent")
	}
	if got := oneLine("a\r\nBcc: x"); bytes.ContainsAny([]byte(got), "\r\n") {
		t.Errorf("%q", got)
	}
}
