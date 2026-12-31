// Package smtp receives mail: from other servers on port 25, and from the
// users' programs on the submission ports.
package smtp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/textproto"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/infoma-tech/holub/internal/address"
	"github.com/infoma-tech/holub/internal/metrics"
	"github.com/infoma-tech/holub/internal/store"
)

const (
	maxMessage = 50 << 20
	maxHeader  = 1 << 20
	maxHops    = 100 // Received headers, to stop loops
	dateFormat = "Mon, 2 Jan 2006 15:04:05 -0700"
	// checkTimeout bounds the DNS lookups for one message.
	checkTimeout = 30 * time.Second
)

// Inbound accepts mail for the store's addresses, and for nobody else.
type Inbound struct {
	Hostname string
	Store    *store.Store
	Resolver Resolver
	Log      *slog.Logger
	TLS      *tls.Config // nil disables STARTTLS
	TempDir  string      // holds messages while they are checked
	Metrics  *metrics.Metrics
}

// Server returns a server that is ready to Serve.
func (in *Inbound) Server() *smtp.Server {
	s := smtp.NewServer(smtp.BackendFunc(func(c *smtp.Conn) (smtp.Session, error) {
		ip := remoteIP(c.Conn())
		return &session{in: in, conn: c, ip: ip, log: in.Log.With("remote", ip.String())}, nil
	}))
	s.Domain = in.Hostname
	s.TLSConfig = in.TLS
	configure(s, in.Log)
	return s
}

func configure(s *smtp.Server, log *slog.Logger) {
	s.MaxMessageBytes = maxMessage
	s.MaxRecipients = 100
	s.ReadTimeout = 5 * time.Minute
	s.WriteTimeout = 5 * time.Minute
	s.ErrorLog = slog.NewLogLogger(log.Handler(), slog.LevelInfo)
}

func remoteIP(c net.Conn) net.IP {
	if a, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		if v4 := a.IP.To4(); v4 != nil {
			return v4
		}
		return a.IP
	}
	return net.IPv4zero
}

type session struct {
	in   *Inbound
	conn *smtp.Conn
	ip   net.IP
	log  *slog.Logger

	from       address.Address // zero for a bounce
	recipients []string        // addresses as given
	accounts   []int64         // without duplicates
	messageID  string
}

func (s *session) Reset() {
	s.from, s.recipients, s.accounts, s.messageID = address.Address{}, nil, nil, ""
}

func (s *session) Logout() error { return nil }

func (s *session) Mail(from string, _ *smtp.MailOptions) error {
	s.Reset()
	if from == "" {
		return nil // a bounce
	}
	a, err := address.Parse(from)
	if err != nil {
		return refuse(501, smtp.EnhancedCode{5, 1, 7}, "Bad sender address")
	}
	s.from = a
	return nil
}

func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	err := s.addRecipient(to)
	if err != nil {
		s.log.Info("recipient refused", "helo", s.helo(), "tls", s.tlsVersion(), "from", s.from.String(), "to", to, "err", err)
		s.in.Metrics.NotAccepted(refusal(err))
	}
	return err
}

func (s *session) addRecipient(to string) error {
	id, err := s.in.Store.Lookup(context.Background(), to)
	switch {
	case errors.Is(err, store.ErrNoDomain):
		return refuse(550, smtp.EnhancedCode{5, 7, 1}, "Not a domain of this server")
	case errors.Is(err, store.ErrNoAddress):
		return refuse(550, smtp.EnhancedCode{5, 1, 1}, "No such address")
	case errors.Is(err, address.ErrInvalid):
		return refuse(501, smtp.EnhancedCode{5, 1, 3}, "Bad recipient address")
	case err != nil:
		s.log.Error("look up recipient", "err", err)
		return tryLater()
	}
	s.recipients = append(s.recipients, to)
	if !slices.Contains(s.accounts, id) {
		s.accounts = append(s.accounts, id)
	}
	return nil
}

func (s *session) Data(r io.Reader) error {
	received := time.Now()
	id := strings.ToLower(rand.Text())
	log := s.log.With("id", id, "helo", s.helo(), "tls", s.tlsVersion(), "from", s.from.String(), "to", s.recipients)
	err := s.accept(r, id, received, log)
	if err != nil {
		log.Info("message refused", "message_id", s.messageID, "duration_ms", time.Since(received).Milliseconds(), "err", err)
		s.in.Metrics.NotAccepted(refusal(err))
	}
	return err
}

// refusal tells whether an SMTP reply is final.
func refusal(err error) bool {
	var reply *smtp.SMTPError
	return errors.As(err, &reply) && reply.Code >= 500
}

// accept checks and delivers a message. Its errors are SMTP replies.
func (s *session) accept(r io.Reader, id string, received time.Time, log *slog.Logger) error {
	f, total, err := receive(s.in.TempDir, r, log)
	if err != nil {
		return err
	}
	defer discard(f)
	header, size, err := s.trustedHeader(f)
	if err != nil {
		return refuse(550, smtp.EnhancedCode{5, 6, 0}, err.Error())
	}

	ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
	defer cancel()
	env := envelope{ip: s.ip, helo: s.helo(), from: s.from}
	v, err := authenticate(ctx, s.in.Resolver, env, f, total)
	if err != nil {
		return refuse(550, smtp.EnhancedCode{5, 7, 1}, "The message needs one From header with one address")
	}
	log = log.With("size", total, "from_domain", v.domain, "spf", v.spf, "dkim", v.dkim, "dmarc", v.dmarc)
	if v.action == reject {
		log.Info("message fails the sender's DMARC policy")
		return refuse(550, smtp.EnhancedCode{5, 7, 1}, "Refused by the DMARC policy of the sender's domain")
	}
	role := store.Inbox
	if v.action == quarantine {
		role = store.Junk
	}

	added := "Return-Path: <" + s.from.String() + ">\r\n" + v.header(s.in.Hostname) + s.receivedHeader(id, received)
	for _, account := range s.accounts {
		body := io.NewSectionReader(f, size, total-size)
		raw := io.MultiReader(strings.NewReader(added), bytes.NewReader(header), body)
		if err := s.deliver(account, role, raw, received); err != nil {
			// The sender will retry for everyone, so accounts already served can get
			// a second copy. That beats losing the message for this one.
			log.Error("deliver", "account", account, "err", err)
			return tryLater()
		}
	}
	s.in.Metrics.Delivered(role == store.Junk, time.Since(received))
	log.Info("message delivered", "mailbox", role, "message_id", s.messageID, "duration_ms", time.Since(received).Milliseconds())
	return nil
}

// receive writes a message to a temporary file. Its errors are SMTP replies.
func receive(dir string, r io.Reader, log *slog.Logger) (f *os.File, size int64, err error) {
	temp, err := os.CreateTemp(dir, "in-")
	if err != nil {
		log.Error("create temporary file", "err", err)
		return nil, 0, tryLater()
	}
	defer func() {
		if err != nil {
			discard(temp)
		}
	}()
	var lines lineChecker
	size, err = io.Copy(io.MultiWriter(temp, &lines), r)
	if err != nil {
		var refusal *smtp.SMTPError
		if errors.As(err, &refusal) { // too large
			return nil, 0, refusal
		}
		log.Info("receive message", "err", err)
		return nil, 0, tryLater()
	}
	// IMAP needs CRLF, and repairing line ends would break DKIM signatures.
	if lines.bare {
		return nil, 0, refuse(550, smtp.EnhancedCode{5, 6, 0}, "Lines must end in CRLF")
	}
	return temp, size, nil
}

func discard(f *os.File) {
	_ = f.Close()
	_ = os.Remove(f.Name())
}

func (s *session) deliver(id int64, role store.Role, raw io.Reader, received time.Time) error {
	ctx := context.Background()
	account, release, err := s.in.Store.Account(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	return account.Deliver(ctx, role, raw, received)
}

// trustedHeader returns the message's header without the fields that only this
// server may write, and the size of the original header. A sender could
// otherwise supply a passing Authentication-Results in this server's name.
func (s *session) trustedHeader(f *os.File) (header []byte, size int64, err error) {
	r := bufio.NewReader(io.NewSectionReader(f, 0, maxHeader))
	var out bytes.Buffer
	hops, drop := 0, false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, 0, errors.New("message header is too long or has no end")
		}
		size += int64(len(line))
		if line == "\r\n" {
			out.WriteString(line)
			return out.Bytes(), size, nil
		}
		if line[0] != ' ' && line[0] != '\t' { // not a continuation of the previous field
			name, value, _ := strings.Cut(line, ":")
			switch textproto.CanonicalMIMEHeaderKey(strings.TrimRight(name, " \t")) {
			case "Received":
				hops++
				drop = false
			case "Message-Id":
				s.messageID = logged(value)
				drop = false
			case "Return-Path":
				drop = true
			case "Authentication-Results":
				// The name can also be on the next line, or behind a comment. Such a
				// field is rare in honest mail, so only a plain foreign name stays.
				drop = !foreign(value, s.in.Hostname)
			default:
				drop = false
			}
		}
		if hops > maxHops {
			return nil, 0, errors.New("too many hops, the message is in a loop")
		}
		if !drop {
			out.WriteString(line)
		}
	}
}

// foreign tells whether the value of an Authentication-Results field starts
// with the plain name of another server.
func foreign(value, hostname string) bool {
	name, _, _ := strings.Cut(strings.TrimSpace(value), ";")
	name, _, _ = strings.Cut(name, " ") // an optional version follows
	domain, err := address.ParseDomain(name)
	return err == nil && domain != hostname
}

// helo returns the name the client gave, or nothing if it is not a domain name.
func (s *session) helo() string {
	domain, err := address.ParseDomain(s.conn.Hostname())
	if err != nil {
		return ""
	}
	return domain
}

func (s *session) tlsVersion() string {
	if state, ok := s.conn.TLSConnectionState(); ok {
		return tls.VersionName(state.Version)
	}
	return "none"
}

// logged shortens what a stranger wrote for the log.
func logged(value string) string {
	value = strings.TrimSpace(value)
	return value[:min(len(value), 200)]
}

func (s *session) receivedHeader(id string, at time.Time) string {
	helo := s.helo()
	if helo == "" {
		helo = "unknown"
	}
	with := "ESMTP"
	if state, ok := s.conn.TLSConnectionState(); ok {
		with = "ESMTPS (" + tls.VersionName(state.Version) + ")"
	}
	return fmt.Sprintf("Received: from %s ([%s])\r\n\tby %s with %s id %s;\r\n\t%s\r\n",
		helo, s.ip, s.in.Hostname, with, id, at.Format(dateFormat))
}

// lineChecker notices CR and LF that are not part of a CRLF.
type lineChecker struct {
	cr   bool
	bare bool
}

func (c *lineChecker) Write(p []byte) (int, error) {
	for _, b := range p {
		if c.cr != (b == '\n') {
			c.bare = true
		}
		c.cr = b == '\r'
	}
	return len(p), nil
}

func refuse(code int, enhanced smtp.EnhancedCode, text string) error {
	return &smtp.SMTPError{Code: code, EnhancedCode: enhanced, Message: text}
}

func tryLater() error {
	return refuse(451, smtp.EnhancedCode{4, 3, 0}, "Temporary problem, try again later")
}
