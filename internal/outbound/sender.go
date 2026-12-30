package outbound

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/textproto"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/infoma-tech/holub/internal/address"
	inbound "github.com/infoma-tech/holub/internal/smtp"
	"github.com/infoma-tech/holub/internal/store"
)

// Sender talks to the mail servers of other domains.
type Sender struct {
	Hostname string // the name in our greeting
	Store    *store.Store
	Resolver inbound.Resolver
	Log      *slog.Logger

	// Tests replace these.
	port    string
	roots   *x509.CertPool
	allowed func(netip.Addr) bool
	policy  func(ctx context.Context, domain string) *policy
}

func NewSender(hostname string, st *store.Store, resolver inbound.Resolver, log *slog.Logger) *Sender {
	s := &Sender{Hostname: hostname, Store: st, Resolver: resolver, Log: log, port: "25", allowed: public}
	s.policy = s.lookupPolicy
	return s
}

// public keeps names under a stranger's control from leading into our network.
func public(ip netip.Addr) bool {
	shared := netip.MustParsePrefix("100.64.0.0/10") // carrier NAT, also used inside clusters
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !shared.Contains(ip)
}

// send returns one result for each recipient.
func (s *Sender) send(ctx context.Context, d store.Delivery, f *os.File) (route, []error) {
	hosts, err := s.mailServers(ctx, d.Domain)
	if err != nil {
		return route{}, same(d, err)
	}
	sts := s.policy(ctx, d.Domain)
	via := route{sts: "none"}
	if sts != nil {
		via.sts = sts.mode
	}
	var last error
	for _, host := range hosts {
		if sts.enforced() && !sts.allows(host) {
			last = cmp.Or(last, fmt.Errorf("%s is not in the domain's MTA-STS policy", host))
			continue
		}
		via.host = host
		client, err := s.connect(ctx, host, sts.enforced())
		if err != nil {
			last = fmt.Errorf("%s: %w", host, err)
			continue
		}
		client.describe(&via)
		reply, results := s.transfer(client, d, f)
		via.reply = reply
		for i, err := range results {
			if err != nil {
				results[i] = fmt.Errorf("%s: %w", host, err)
			}
		}
		return via, results
	}
	return via, same(d, last)
}

// connection is a client and what lies under it.
type connection struct {
	*smtp.Client
	conn net.Conn
}

func (c *connection) describe(r *route) {
	r.remote, _, _ = net.SplitHostPort(c.conn.RemoteAddr().String())
	r.tls = "none"
	if secure, ok := c.conn.(*tls.Conn); ok {
		r.tls = tls.VersionName(secure.ConnectionState().Version)
	}
}

// mailServers returns the hosts that take mail for a domain, best first.
func (s *Sender) mailServers(ctx context.Context, domain string) ([]string, error) {
	records, err := s.Resolver.LookupMX(ctx, domain)
	var dns *net.DNSError
	if errors.As(err, &dns) && dns.IsNotFound {
		// No MX, or no such domain. In the first case the domain itself is the host.
		if _, err := s.Resolver.LookupIPAddr(ctx, domain); err != nil {
			if errors.As(err, &dns) && dns.IsNotFound {
				return nil, permanentError{fmt.Errorf("the domain %s does not exist or takes no mail", domain)}
			}
			return nil, err
		}
		return []string{domain}, nil
	}
	if err != nil && len(records) == 0 {
		return nil, err
	}
	slices.SortStableFunc(records, func(a, b *net.MX) int { return cmp.Compare(a.Pref, b.Pref) })
	var hosts []string
	for _, r := range records {
		if host, err := address.ParseDomain(r.Host); err == nil {
			hosts = append(hosts, host)
		}
	}
	if len(hosts) == 0 { // RFC 7505: a single "." as the host
		return nil, permanentError{fmt.Errorf("the domain %s takes no mail", domain)}
	}
	return hosts[:min(len(hosts), 5)], nil
}

// dial connects to the first address of a host that answers.
func (s *Sender) dial(ctx context.Context, host, port string) (net.Conn, error) {
	addrs, err := s.Resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	// IPv4 first: many receivers judge mail over IPv6 more strictly.
	slices.SortStableFunc(addrs, func(a, b net.IPAddr) int { return cmp.Compare(len(a.IP.To4()), len(b.IP.To4())) * -1 })
	last := errors.New("no public address")
	for _, a := range addrs[:min(len(addrs), 4)] {
		ip, ok := netip.AddrFromSlice(a.IP)
		if ip = ip.Unmap(); !ok || !s.allowed(ip) {
			continue
		}
		dialer := net.Dialer{Timeout: 30 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		last = err
	}
	return nil, last
}

// connect returns a client that is ready for MAIL. If the policy does not ask
// for a verified certificate, any encryption is better than none, and none is
// better than no delivery.
func (s *Sender) connect(ctx context.Context, host string, verified bool) (*connection, error) {
	client, err := s.open(ctx, host, &tls.Config{ServerName: host, RootCAs: s.roots, InsecureSkipVerify: !verified}, verified)
	var broken handshakeError
	if errors.As(err, &broken) && !verified {
		return s.open(ctx, host, nil, false)
	}
	return client, err
}

type handshakeError struct{ error }

// open starts the conversation itself up to STARTTLS, because the library would
// introduce us as "localhost" there.
func (s *Sender) open(ctx context.Context, host string, config *tls.Config, needTLS bool) (*connection, error) {
	conn, err := s.dial(ctx, host, s.port)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	fail := func(err error) (*connection, error) {
		stop()
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Minute))
	// Nothing may follow the reply to STARTTLS in the clear: it could come from
	// an attacker. A buffer of our own shows whether something did.
	buffered := bufio.NewReader(io.LimitReader(conn, 1<<16))
	text := textproto.NewReader(buffered)
	if _, _, err := text.ReadResponse(220); err != nil {
		return fail(err)
	}
	if _, err := fmt.Fprintf(conn, "EHLO %s\r\n", s.Hostname); err != nil {
		return fail(err)
	}
	_, reply, err := text.ReadResponse(250)
	var refused *textproto.Error
	if err != nil && !errors.As(err, &refused) { // a server without EHLO gets HELO later
		return fail(err)
	}
	offered := slices.ContainsFunc(strings.Split(reply, "\n"), func(l string) bool { return strings.EqualFold(strings.TrimSpace(l), "STARTTLS") })
	switch {
	case offered && config != nil:
		if _, err := io.WriteString(conn, "STARTTLS\r\n"); err != nil {
			return fail(err)
		}
		if _, _, err := text.ReadResponse(220); err != nil {
			return fail(handshakeError{fmt.Errorf("starttls: %v", err)}) // its code says nothing about the recipient
		}
		if buffered.Buffered() > 0 {
			return fail(errors.New("the server sent data between STARTTLS and TLS"))
		}
		secure := tls.Client(conn, config)
		if err := secure.HandshakeContext(ctx); err != nil {
			return fail(handshakeError{fmt.Errorf("tls: %w", err)})
		}
		conn = secure
	case needTLS:
		return fail(errors.New("the domain's MTA-STS policy requires TLS, but the server does not offer it"))
	}
	_ = conn.SetDeadline(time.Time{})
	client := smtp.NewClient(&greetedConn{Conn: conn, greeting: strings.NewReader("220 \r\n")})
	if err := client.Hello(s.Hostname); err != nil {
		return fail(err)
	}
	return &connection{client, conn}, nil
}

// greetedConn repeats the greeting, which the library waits for.
type greetedConn struct {
	net.Conn
	greeting *strings.Reader
}

func (c *greetedConn) Read(p []byte) (int, error) {
	if c.greeting.Len() > 0 {
		return c.greeting.Read(p)
	}
	return c.Conn.Read(p)
}

// transfer sends the message. It returns the reply to it, and one result for
// each recipient.
func (s *Sender) transfer(c *connection, d store.Delivery, f *os.File) (reply string, results []error) {
	defer func() { _ = c.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", same(d, err)
	}
	if err := c.Mail(d.Sender, &smtp.MailOptions{Size: info.Size()}); err != nil {
		return "", same(d, err)
	}
	results = make([]error, len(d.Recipients))
	accepted := 0
	for i, r := range d.Recipients {
		if results[i] = c.Rcpt(r.Address, nil); results[i] == nil {
			accepted++
		}
	}
	if accepted == 0 {
		_ = c.Quit()
		return "", results
	}
	w, err := c.Data()
	if err == nil {
		if _, err = io.Copy(w, io.NewSectionReader(f, 0, info.Size())); err == nil {
			// Closing after a failed copy would end the message, cut short.
			var answer *smtp.DataResponse
			if answer, err = w.CloseWithResponse(); err == nil {
				reply = oneLine(answer.StatusText)
			}
		}
	}
	for i := range results {
		if results[i] == nil {
			results[i] = err
		}
	}
	if err == nil {
		_ = c.Quit()
	}
	return reply, results
}
