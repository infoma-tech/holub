// Command mailauth checks stored messages with mox's SPF, DKIM and DMARC
// packages and prints the outcome next to what the server that first received
// each message wrote in its headers. It is a throwaway M0 spike.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mjl-/mox/dkim"
	"github.com/mjl-/mox/dmarc"
	"github.com/mjl-/mox/dns"
	"github.com/mjl-/mox/message"
	"github.com/mjl-/mox/smtp"
	"github.com/mjl-/mox/spf"
)

func main() {
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, path := range flag.Args() {
		raw, err := os.ReadFile(path)
		if err != nil {
			log.Fatal(err)
		}
		then, env, err := recorded(raw)
		if err != nil {
			fmt.Printf("%s: skipped: %v\n", filepath.Base(path), err)
			continue
		}
		now, err := check(ctx, newDoH(), env, raw)
		if err != nil {
			fmt.Printf("%s: %v\n", filepath.Base(path), err)
			continue
		}
		fmt.Printf("%s\n  then %s\n  now  %s\n", filepath.Base(path), then, now)
	}
}

// envelope is what the SMTP session knew about the message.
type envelope struct {
	ip   net.IP
	helo string
	from string
}

type verdict struct {
	spf   string
	dkim  []string
	dmarc string
	// reject is whether the sender's DMARC policy asks to refuse the message.
	reject bool
}

func (v verdict) String() string {
	s := fmt.Sprintf("spf=%s dkim=[%s]", v.spf, strings.Join(v.dkim, ", "))
	if v.dmarc != "" {
		s += fmt.Sprintf(" dmarc=%s reject=%t", v.dmarc, v.reject)
	}
	return s
}

func check(ctx context.Context, resolver dns.Resolver, env envelope, raw []byte) (verdict, error) {
	elog := slog.New(slog.DiscardHandler)
	r := bytes.NewReader(raw)

	from, _, _, err := message.From(elog, false, r, nil)
	if err != nil {
		return verdict{}, fmt.Errorf("from header: %w", err)
	}
	sender, err := smtp.ParseAddress(env.from)
	if err != nil {
		return verdict{}, fmt.Errorf("envelope sender %q: %w", env.from, err)
	}
	helo, err := dns.ParseDomain(env.helo)
	if err != nil {
		return verdict{}, fmt.Errorf("helo %q: %w", env.helo, err)
	}

	received, spfDomain, _, _, spfErr := spf.Verify(ctx, elog, resolver, spf.Args{
		RemoteIP:          env.ip,
		MailFromLocalpart: sender.Localpart,
		MailFromDomain:    sender.Domain,
		HelloDomain:       dns.IPDomain{Domain: helo},
		LocalIP:           net.IPv4(127, 0, 0, 1),
		LocalHostname:     dns.Domain{ASCII: "localhost"},
	})
	v := verdict{spf: string(received.Result)}
	if spfErr != nil {
		v.spf += " (" + spfErr.Error() + ")"
	}

	accept := func(*dkim.Sig) error { return nil }
	results, err := dkim.Verify(ctx, elog, resolver, false, accept, r, true)
	if err != nil {
		return v, fmt.Errorf("dkim: %w", err)
	}
	for _, res := range results {
		s := string(res.Status)
		if res.Sig != nil {
			s += " " + res.Sig.Domain.ASCII
		}
		if res.Err != nil {
			s += " (" + res.Err.Error() + ")"
		}
		v.dkim = append(v.dkim, s)
	}

	_, policy := dmarc.Verify(ctx, elog, resolver, from.Domain, results, received.Result, &spfDomain, false)
	v.dmarc, v.reject = string(policy.Status), policy.Reject
	return v, nil
}

var (
	spfField   = regexp.MustCompile(`(client-ip|helo|envelope-from)="?([^";\s]+)`)
	dkimResult = regexp.MustCompile(`\bdkim=(\w+)`)
)

// recorded reads the session details and the original verdict that the
// receiving server left in the headers.
func recorded(raw []byte) (verdict, envelope, error) {
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return verdict{}, envelope{}, err
	}
	header := m.Header.Get("Received-SPF")
	fields := map[string]string{}
	for _, f := range spfField.FindAllStringSubmatch(header, -1) {
		fields[f[1]] = f[2]
	}
	env := envelope{ip: net.ParseIP(fields["client-ip"]), helo: strings.TrimSuffix(fields["helo"], "."), from: fields["envelope-from"]}
	if env.ip == nil || env.from == "" || env.helo == "" {
		return verdict{}, envelope{}, fmt.Errorf("no session details in Received-SPF")
	}
	result, _, _ := strings.Cut(header, " ")
	v := verdict{spf: strings.ToLower(result)}
	for _, h := range m.Header["Authentication-Results"] {
		for _, f := range dkimResult.FindAllStringSubmatch(h, -1) {
			v.dkim = append(v.dkim, f[1])
		}
	}
	return v, env, nil
}
