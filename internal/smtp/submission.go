package smtp

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/textproto"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-msgauth/dkim"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/infoma-tech/holub/internal/address"
	"github.com/infoma-tech/holub/internal/metrics"
	"github.com/infoma-tech/holub/internal/store"
)

// Submission accepts mail from the users' own programs, after a login.
type Submission struct {
	Hostname string
	Store    *store.Store
	Log      *slog.Logger
	TLS      *tls.Config // for STARTTLS; a login needs TLS
	TempDir  string
	Queued   func(account int64) // called when an account has new mail to send
	Metrics  *metrics.Metrics
}

// Server returns a server that is ready to Serve, on a plain listener with
// STARTTLS or on a TLS listener.
func (sub *Submission) Server() *smtp.Server {
	s := smtp.NewServer(smtp.BackendFunc(func(c *smtp.Conn) (smtp.Session, error) {
		return &submitter{sub: sub, log: sub.Log.With("remote", remoteIP(c.Conn()).String())}, nil
	}))
	s.Domain = sub.Hostname
	s.TLSConfig = sub.TLS
	configure(s, sub.Log)
	return s
}

type submitter struct {
	sub     *Submission
	log     *slog.Logger
	account int64 // 0 before the login

	from       address.Address
	recipients []string
}

func (s *submitter) Reset()        { s.from, s.recipients = address.Address{}, nil }
func (s *submitter) Logout() error { return nil }

func (s *submitter) AuthMechanisms() []string { return []string{sasl.Plain} }

func (s *submitter) Auth(mechanism string) (sasl.Server, error) {
	if mechanism != sasl.Plain {
		return nil, smtp.ErrAuthUnknownMechanism
	}
	return sasl.NewPlainServer(func(identity, username, password string) error {
		if identity != "" && identity != username {
			return smtp.ErrAuthFailed
		}
		id, err := s.sub.Store.Login(context.Background(), username, password)
		if errors.Is(err, store.ErrLogin) {
			s.log.Info("submission login failed", "user", username)
			s.sub.Metrics.Login("submission", false)
			return smtp.ErrAuthFailed
		} else if err != nil {
			s.log.Error("submission login", "err", err)
			return tryLater()
		}
		s.account = id
		s.log = s.log.With("account", id)
		s.log.Info("submission login", "user", username)
		s.sub.Metrics.Login("submission", true)
		return nil
	}), nil
}

func (s *submitter) Mail(from string, _ *smtp.MailOptions) error {
	if s.account == 0 {
		return smtp.ErrAuthRequired
	}
	s.Reset()
	a, err := address.Parse(from)
	if err != nil {
		return refuse(501, smtp.EnhancedCode{5, 1, 7}, "Bad sender address")
	}
	if err := s.sub.checkOwner(s.account, from); err != nil {
		return err
	}
	s.from = a
	return nil
}

// checkOwner lets users write only in their own name.
func (sub *Submission) checkOwner(account int64, addr string) error {
	id, err := sub.Store.Lookup(context.Background(), addr)
	if err == nil && id == account {
		return nil
	}
	if err == nil || errors.Is(err, store.ErrNoDomain) || errors.Is(err, store.ErrNoAddress) || errors.Is(err, address.ErrInvalid) {
		return refuse(550, smtp.EnhancedCode{5, 7, 1}, "This is not an address of your account")
	}
	sub.Log.Error("look up sender", "err", err)
	return tryLater()
}

func (s *submitter) Rcpt(to string, _ *smtp.RcptOptions) error {
	to, err := s.sub.CheckRecipient(to)
	if err == nil && !slices.Contains(s.recipients, to) {
		s.recipients = append(s.recipients, to)
	}
	return err
}

// CheckRecipient returns an address in its usual form, or an *smtp.SMTPError if
// no mail can go there.
func (sub *Submission) CheckRecipient(to string) (string, error) {
	a, err := address.Parse(to)
	if err != nil {
		return "", refuse(501, smtp.EnhancedCode{5, 1, 3}, "Bad recipient address")
	}
	_, err = sub.Store.Lookup(context.Background(), to)
	switch {
	case errors.Is(err, store.ErrNoAddress): // in a domain of this server
		return "", refuse(550, smtp.EnhancedCode{5, 1, 1}, "No such address")
	case err != nil && !errors.Is(err, store.ErrNoDomain):
		sub.Log.Error("look up recipient", "err", err)
		return "", tryLater()
	}
	return a.String(), nil
}

func (s *submitter) Data(r io.Reader) error {
	f, size, err := receive(s.sub.TempDir, r, s.log)
	if err != nil {
		return err
	}
	defer discard(f)
	err = s.sub.submit(s.log, Mail{Account: s.account, Sender: s.from.String(), Recipients: s.recipients}, "ESMTPSA", f, size)
	if err != nil {
		s.log.Info("submission refused", "from", s.from.String(), "to", s.recipients, "size", size, "err", err)
	}
	return err
}

// Mail is a message to send, without its content.
type Mail struct {
	Account    int64
	Sender     string
	Recipients []string // checked with CheckRecipient
	// Stored says that the message is in the account already. Then no copy goes
	// to Sent, and it may be sent more than once.
	Stored bool
}

const viaHTTP = "HTTP"

// Submit sends a message that the user wrote here or sent over JMAP. If
// the message is refused, the error is an *smtp.SMTPError, and if it was sent
// before, store.ErrSent.
func (sub *Submission) Submit(m Mail, write func(io.Writer) error) error {
	f, err := os.CreateTemp(sub.TempDir, "web-")
	if err != nil {
		return err
	}
	defer discard(f)
	w := bufio.NewWriter(f)
	if err := write(w); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if size > maxMessage {
		return refuse(552, smtp.EnhancedCode{5, 3, 4}, "The message is too large")
	}
	return sub.submit(sub.Log, m, viaHTTP, f, size)
}

func (sub *Submission) submit(log *slog.Logger, m Mail, protocol string, f *os.File, size int64) error {
	started := time.Now()
	from, err := fromAddress(io.NewSectionReader(f, 0, size))
	if err != nil {
		return refuse(550, smtp.EnhancedCode{5, 6, 0}, "The message needs one From header with one address")
	}
	if err := sub.checkOwner(m.Account, from); err != nil {
		return err
	}
	id := strings.ToLower(rand.Text())
	header, public, bodyAt, err := sub.completeHeader(f, id, protocol)
	if err != nil {
		return refuse(550, smtp.EnhancedCode{5, 6, 0}, err.Error())
	}
	body := func() io.Reader { return io.NewSectionReader(f, bodyAt, size-bodyAt) }

	ctx := context.Background()
	domain, err := address.ParseDomain(from[strings.LastIndexByte(from, '@')+1:])
	if err != nil {
		return refuse(550, smtp.EnhancedCode{5, 6, 0}, "Bad From address")
	}
	keys, err := sub.Store.DKIMKeys(ctx, domain)
	if err != nil {
		log.Error("load dkim keys", "err", err)
		return tryLater()
	}
	signatures, err := sign(io.MultiReader(bytes.NewReader(public), body()), domain, keys)
	if err != nil {
		log.Error("sign message", "err", err)
		return tryLater()
	}

	account, release, err := sub.Store.Account(ctx, m.Account)
	if err != nil {
		log.Error("open account", "err", err)
		return tryLater()
	}
	defer release()
	out := store.Submission{
		ID:         id,
		Message:    io.MultiReader(strings.NewReader(signatures), bytes.NewReader(public), body()),
		Sender:     m.Sender,
		Recipients: m.Recipients,
		Draft:      protocol == viaHTTP && !m.Stored,
	}
	if !m.Stored {
		out.Copy = io.MultiReader(bytes.NewReader(header), body())
	}
	err = account.Submit(ctx, out)
	if errors.Is(err, store.ErrSent) {
		return err
	} else if err != nil {
		log.Error("submit", "err", err)
		return tryLater()
	}
	log.Info("message submitted", "id", id, "via", protocol, "from", m.Sender, "to", m.Recipients, "size", size,
		"dkim_keys", len(keys), "duration_ms", time.Since(started).Milliseconds())
	if protocol == viaHTTP {
		sub.Metrics.Submitted("http")
	} else {
		sub.Metrics.Submitted("smtp")
	}
	sub.Queued(m.Account)
	return nil
}

// completeHeader adds what every message needs and the program left out. It
// returns the header for the Sent copy, the public one without Bcc, and where
// the body starts.
func (sub *Submission) completeHeader(f *os.File, id, protocol string) (header, public []byte, bodyAt int64, err error) {
	r := bufio.NewReader(io.NewSectionReader(f, 0, maxHeader))
	have := map[string]bool{}
	var all, shown bytes.Buffer
	key := ""
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, nil, 0, errors.New("message header is too long or has no end")
		}
		bodyAt += int64(len(line))
		if line == "\r\n" {
			break
		}
		if line[0] != ' ' && line[0] != '\t' {
			name, _, ok := strings.Cut(line, ":")
			if !ok {
				return nil, nil, 0, errors.New("message header has a line without a colon")
			}
			key = textproto.CanonicalMIMEHeaderKey(strings.TrimRight(name, " \t"))
			have[key] = true
		}
		if key == "Return-Path" {
			continue
		}
		all.WriteString(line)
		if key != "Bcc" && key != "Resent-Bcc" {
			shown.WriteString(line)
		}
	}
	now := time.Now().Format(dateFormat)
	// Without the user's IP address, which is nobody's business.
	added := fmt.Sprintf("Received: by %s with %s id %s;\r\n\t%s\r\n", sub.Hostname, protocol, id, now)
	if !have["Date"] {
		added += "Date: " + now + "\r\n"
	}
	if !have["Message-Id"] {
		added += "Message-ID: <" + id + "@" + sub.Hostname + ">\r\n"
	}
	finish := func(b *bytes.Buffer) []byte { return []byte(added + b.String() + "\r\n") }
	return finish(&all), finish(&shown), bodyAt, nil
}

// signedFields are protected by DKIM. Each is named twice, so that nobody can
// add another one either.
var signedFields = func() []string {
	fields := []string{"From", "Reply-To", "To", "Cc", "Subject", "Date", "Message-ID", "In-Reply-To", "References",
		"MIME-Version", "Content-Type", "Content-Transfer-Encoding"}
	return append(fields, fields...)
}()

// sign returns a DKIM-Signature header for each key.
func sign(msg io.Reader, domain string, keys []store.DKIMKey) (string, error) {
	var signers []*dkim.Signer
	var writers []io.Writer
	defer func() {
		for _, s := range signers {
			_ = s.Close() // ends its goroutine if copying failed
		}
	}()
	for _, k := range keys {
		s, err := dkim.NewSigner(&dkim.SignOptions{
			Domain: domain, Selector: k.Selector, Signer: k.Private, HeaderKeys: signedFields,
			HeaderCanonicalization: dkim.CanonicalizationRelaxed, BodyCanonicalization: dkim.CanonicalizationRelaxed,
		})
		if err != nil {
			return "", err
		}
		signers = append(signers, s)
		writers = append(writers, s)
	}
	if _, err := io.Copy(io.MultiWriter(writers...), msg); err != nil {
		return "", err
	}
	var out strings.Builder
	for _, s := range signers {
		if err := s.Close(); err != nil {
			return "", err
		}
		out.WriteString(s.Signature())
	}
	return out.String(), nil
}

// DKIMRecord returns the DNS record with which receivers check a signature.
func DKIMRecord(public crypto.PublicKey) (string, error) {
	kind, key := "rsa", []byte(nil)
	switch k := public.(type) {
	case ed25519.PublicKey:
		kind, key = "ed25519", k // RFC 8463: the bare key
	default:
		der, err := x509.MarshalPKIXPublicKey(k)
		if err != nil {
			return "", err
		}
		key = der
	}
	return "v=DKIM1; k=" + kind + "; p=" + base64.StdEncoding.EncodeToString(key), nil
}
