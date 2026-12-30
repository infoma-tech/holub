package smtp

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"strings"

	"blitiri.com.ar/go/spf"
	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
	"github.com/emersion/go-msgauth/dkim"
	"github.com/emersion/go-msgauth/dmarc"
	"golang.org/x/net/publicsuffix"

	"github.com/infoma-tech/holub/internal/address"
)

// maxSignatures is how many DKIM signatures of a message are checked.
const maxSignatures = 10

type action int

const (
	accept     action = iota // to INBOX
	quarantine               // to Junk
	reject
)

// envelope is what the SMTP session knows about a message.
type envelope struct {
	ip   net.IP
	helo string          // empty if the client gave no valid domain name
	from address.Address // zero for bounces, which have no sender
}

// verdict is what the checks of a message found.
type verdict struct {
	action  action
	results []string // for Authentication-Results
	domain  string   // of the From header
	spf     string
	dkim    string // the domains that signed, or none
	dmarc   string
}

func (v verdict) header(hostname string) string {
	return "Authentication-Results: " + hostname + ";\r\n\t" + strings.Join(v.results, ";\r\n\t") + "\r\n"
}

// authenticate checks SPF, DKIM and DMARC. An error means that the message has
// no usable From header.
func authenticate(ctx context.Context, resolver Resolver, env envelope, msg io.ReaderAt, size int64) (verdict, error) {
	from, err := fromDomain(io.NewSectionReader(msg, 0, size))
	if err != nil {
		return verdict{action: reject}, err
	}
	lookupTXT := func(name string) ([]string, error) { return resolver.LookupTXT(ctx, name) }

	identity, property := env.from.Domain, "smtp.mailfrom"
	if identity == "" { // a bounce
		identity, property = env.helo, "smtp.helo"
	}
	spfResult := spf.None
	if identity != "" {
		spfResult, _ = spf.CheckHostWithSender(env.ip, env.helo, env.from.String(), spf.WithContext(ctx), spf.WithResolver(resolver))
	}
	results := []string{fmt.Sprintf("spf=%s %s=%s", spfResult, property, identity)}
	var passed []string // domains that vouch for the message
	spfPassed := spfResult == spf.Pass
	if spfPassed {
		passed = append(passed, identity)
	}

	// An error besides that of a single signature leaves the others unchecked,
	// which counts as not signed.
	signatures, _ := dkim.VerifyWithOptions(io.NewSectionReader(msg, 0, size), &dkim.VerifyOptions{LookupTXT: lookupTXT, MaxVerifications: maxSignatures})
	if len(signatures) == 0 {
		results = append(results, "dkim=none")
	}
	var signers []string
	unsure := spfResult == spf.TempError
	for _, s := range signatures {
		result := "fail"
		switch {
		case s.Err == nil:
			result = "pass"
		case dkim.IsTempFail(s.Err):
			result = "temperror"
			unsure = true
		case dkim.IsPermFail(s.Err):
			result = "permerror"
		}
		// The domain is the sender's text, so it goes into a header only if valid.
		domain, err := address.ParseDomain(s.Domain)
		if err != nil {
			results = append(results, "dkim=permerror")
			continue
		}
		results = append(results, fmt.Sprintf("dkim=%s header.d=%s", result, domain))
		if s.Err == nil {
			signers = append(signers, domain)
		}
	}
	passed = append(passed, signers...)

	policy, status := lookupPolicy(from, lookupTXT)
	if status == "" {
		spfDomain := ""
		if spfPassed {
			spfDomain = identity
		}
		switch {
		case policy.passes(from, spfDomain, signers):
			status = "pass"
		case unsure:
			status = "temperror"
		default:
			status = "fail"
		}
	}
	results = append(results, fmt.Sprintf("dmarc=%s header.from=%s", status, from))

	return verdict{
		action:  decide(status, policy, len(passed) > 0),
		results: results,
		domain:  from,
		spf:     string(spfResult),
		dkim:    cmp.Or(strings.Join(signers, ","), "none"),
		dmarc:   status,
	}, nil
}

// decide applies the sender's DMARC policy, and distrusts mail that nobody
// vouches for.
func decide(status string, p policy, vouched bool) action {
	switch status {
	case "pass":
		return accept
	case "temperror":
		// Not INBOX: a forger can cause this with a signature whose key does not
		// resolve. Not a refusal either: a real sender's DNS can be down.
		return quarantine
	case "fail":
		// The domain owner can apply the policy to only a share of the mail. The
		// rest gets the next milder one.
		sampled := rand.IntN(100) < p.percent
		switch {
		case p.action == dmarc.PolicyReject && sampled:
			return reject
		case p.action == dmarc.PolicyReject, p.action == dmarc.PolicyQuarantine && sampled:
			return quarantine
		}
	}
	// No policy applies. Mail that passed neither SPF nor DKIM for any domain is
	// anonymous, and today that is almost always spam or forgery.
	if !vouched {
		return quarantine
	}
	return accept
}

// policy is a DMARC policy as it applies to one From domain.
type policy struct {
	action     dmarc.Policy
	percent    int
	strictSPF  bool
	strictDKIM bool
}

// lookupPolicy finds the policy for a domain: its own, or else that of its
// organization. The status is empty if there is one, and otherwise the DMARC
// result that follows from its absence.
func lookupPolicy(domain string, lookupTXT func(string) ([]string, error)) (p policy, status string) {
	options := &dmarc.LookupOptions{LookupTXT: lookupTXT}
	record, err := dmarc.LookupWithOptions(domain, options)
	inherited := false
	if errors.Is(err, dmarc.ErrNoPolicy) {
		if org := organization(domain); org != domain {
			record, err = dmarc.LookupWithOptions(org, options)
			inherited = true
		}
	}
	switch {
	case errors.Is(err, dmarc.ErrNoPolicy):
		return policy{}, "none"
	case dmarc.IsTempFail(err):
		return policy{}, "temperror"
	case err != nil:
		return policy{}, "permerror"
	}
	p = policy{
		action:     record.Policy,
		percent:    100,
		strictSPF:  record.SPFAlignment == dmarc.AlignmentStrict,
		strictDKIM: record.DKIMAlignment == dmarc.AlignmentStrict,
	}
	if inherited && record.SubdomainPolicy != "" {
		p.action = record.SubdomainPolicy
	}
	if record.Percent != nil {
		p.percent = *record.Percent
	}
	return p, ""
}

// passes tells whether a domain that passed SPF or DKIM is aligned with the
// From domain. That is what DMARC adds: the visible sender counts.
func (p policy) passes(from, spfDomain string, signers []string) bool {
	if spfDomain != "" && aligned(from, spfDomain, p.strictSPF) {
		return true
	}
	for _, s := range signers {
		if aligned(from, s, p.strictDKIM) {
			return true
		}
	}
	return false
}

func aligned(a, b string, strict bool) bool {
	return a == b || !strict && organization(a) == organization(b)
}

// organization returns the registered domain that a name belongs to.
func organization(domain string) string {
	org, err := publicsuffix.EffectiveTLDPlusOne(domain)
	if err != nil {
		return domain // itself a public suffix
	}
	return org
}

// fromDomain returns the domain of the From header.
func fromDomain(msg io.Reader) (string, error) {
	addr, err := fromAddress(msg)
	if err != nil {
		return "", err
	}
	return address.ParseDomain(addr[strings.LastIndexByte(addr, '@')+1:])
}

// fromAddress returns the address in the From header. A message must have
// exactly one, or it is unclear who sent it.
func fromAddress(msg io.Reader) (string, error) {
	fields, err := textproto.ReadHeader(bufio.NewReader(msg))
	if err != nil {
		return "", err
	}
	if n := len(fields.Values("From")); n != 1 {
		return "", fmt.Errorf("%d From headers", n)
	}
	var h mail.Header
	h.Header.Header = fields
	list, err := h.AddressList("From")
	if err != nil {
		return "", err
	}
	if len(list) != 1 {
		return "", fmt.Errorf("%d From addresses", len(list))
	}
	return list[0].Address, nil
}
