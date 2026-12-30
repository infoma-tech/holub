// Package discovery serves what others need to find this server: settings for
// mail programs, and the MTA-STS policy for servers that send mail here.
package discovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"text/template"

	"github.com/infoma-tech/holub/internal/address"
	"github.com/infoma-tech/holub/internal/store"
)

type Handler struct {
	Hostname string
	Store    *store.Store
	Log      *slog.Logger
}

// Policy returns the MTA-STS policy of the domains here, and its id for DNS.
// Servers that sent mail before then refuse to do it without verified TLS.
func Policy(hostname string) (text, id string) {
	text = "version: STSv1\r\nmode: enforce\r\nmx: " + hostname + "\r\nmax_age: 604800\r\n"
	sum := sha256.Sum256([]byte(text))
	return text, hex.EncodeToString(sum[:8])
}

// Register adds the pages, which need no login.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /.well-known/mta-sts.txt", h.policy)
	mux.HandleFunc("GET /mail/config-v1.1.xml", h.autoconfig)
	mux.HandleFunc("GET /.well-known/autoconfig/mail/config-v1.1.xml", h.autoconfig)
	mux.HandleFunc("GET /apple.mobileconfig", h.profile)
}

// domain returns the served domain that the request's host is about, or answers
// the request itself.
func (h *Handler) domain(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	domain, err := address.ParseDomain(name)
	if err != nil {
		http.NotFound(w, r)
		return "", false
	}
	serves, err := h.Store.Serves(context.WithoutCancel(r.Context()), domain)
	if err != nil {
		h.Log.Error("look up domain", "err", err)
		http.Error(w, "temporary problem", http.StatusInternalServerError)
		return "", false
	}
	if !serves {
		http.NotFound(w, r)
	}
	return domain, serves
}

func host(r *http.Request) string {
	if name, _, err := net.SplitHostPort(r.Host); err == nil {
		return name
	}
	return r.Host
}

func (h *Handler) policy(w http.ResponseWriter, r *http.Request) {
	name, ok := strings.CutPrefix(strings.ToLower(host(r)), "mta-sts.")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if _, ok := h.domain(w, r, name); !ok {
		return
	}
	text, _ := Policy(h.Hostname)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(text))
}

type settings struct {
	Domain, Hostname, Address, Name, Password string
	ID, AccountID                             string
}

func render(w http.ResponseWriter, t *template.Template, s settings) {
	_ = t.Execute(w, s)
}

func parse(text string) *template.Template {
	escape := func(s string) (string, error) {
		var b strings.Builder
		err := xml.EscapeText(&b, []byte(s))
		return b.String(), err
	}
	return template.Must(template.New("").Funcs(template.FuncMap{"x": escape}).Parse(text))
}

// The format of Thunderbird, which other programs read too.
var autoconfigXML = parse(`<?xml version="1.0" encoding="UTF-8"?>
<clientConfig version="1.1">
  <emailProvider id="{{x .Domain}}">
    <domain>{{x .Domain}}</domain>
    <displayName>{{x .Domain}}</displayName>
    <incomingServer type="imap">
      <hostname>{{x .Hostname}}</hostname>
      <port>993</port>
      <socketType>SSL</socketType>
      <authentication>password-cleartext</authentication>
      <username>%EMAILADDRESS%</username>
    </incomingServer>
    <outgoingServer type="smtp">
      <hostname>{{x .Hostname}}</hostname>
      <port>465</port>
      <socketType>SSL</socketType>
      <authentication>password-cleartext</authentication>
      <username>%EMAILADDRESS%</username>
    </outgoingServer>
  </emailProvider>
</clientConfig>
`)

func (h *Handler) autoconfig(w http.ResponseWriter, r *http.Request) {
	domain, ok := h.domain(w, r, strings.TrimPrefix(strings.ToLower(host(r)), "autoconfig."))
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	render(w, autoconfigXML, settings{Domain: domain, Hostname: h.Hostname})
}

// Without a password in the profile, the device asks for it.
var profileXML = parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>PayloadType</key><string>Configuration</string>
  <key>PayloadVersion</key><integer>1</integer>
  <key>PayloadIdentifier</key><string>holub.{{x .ID}}</string>
  <key>PayloadUUID</key><string>{{x .ID}}</string>
  <key>PayloadDisplayName</key><string>{{x .Address}}</string>
  <key>PayloadContent</key>
  <array>
    <dict>
      <key>PayloadType</key><string>com.apple.mail.managed</string>
      <key>PayloadVersion</key><integer>1</integer>
      <key>PayloadIdentifier</key><string>holub.{{x .ID}}.mail</string>
      <key>PayloadUUID</key><string>{{x .AccountID}}</string>
      <key>PayloadDisplayName</key><string>{{x .Address}}</string>
      <key>EmailAccountType</key><string>EmailTypeIMAP</string>
      <key>EmailAccountDescription</key><string>{{x .Address}}</string>
      {{- if .Name}}
      <key>EmailAccountName</key><string>{{x .Name}}</string>
      {{- end}}
      <key>EmailAddress</key><string>{{x .Address}}</string>
      <key>IncomingMailServerAuthentication</key><string>EmailAuthPassword</string>
      <key>IncomingMailServerHostName</key><string>{{x .Hostname}}</string>
      <key>IncomingMailServerPortNumber</key><integer>993</integer>
      <key>IncomingMailServerUseSSL</key><true/>
      <key>IncomingMailServerUsername</key><string>{{x .Address}}</string>
      {{- if .Password}}
      <key>IncomingPassword</key><string>{{x .Password}}</string>
      {{- end}}
      <key>OutgoingMailServerAuthentication</key><string>EmailAuthPassword</string>
      <key>OutgoingMailServerHostName</key><string>{{x .Hostname}}</string>
      <key>OutgoingMailServerPortNumber</key><integer>465</integer>
      <key>OutgoingMailServerUseSSL</key><true/>
      <key>OutgoingMailServerUsername</key><string>{{x .Address}}</string>
      <key>OutgoingPasswordSameAsIncomingPassword</key><true/>
    </dict>
  </array>
</dict>
</plist>
`)

// profile does not check that the address exists, so that nobody can use it to
// find out.
func (h *Handler) profile(w http.ResponseWriter, r *http.Request) {
	a, err := address.Parse(r.FormValue("address"))
	if err != nil {
		http.Error(w, "add ?address=you@example.org", http.StatusBadRequest)
		return
	}
	if _, ok := h.domain(w, r, a.Domain); !ok {
		return
	}
	WriteProfile(w, h.Hostname, Account{Address: a.String()})
}

// Account is what a mail program needs to know besides the server. The name and
// the password may be empty.
type Account struct {
	Address, Name, Password string
}

// WriteProfile answers with the settings for the mail program of Apple.
func WriteProfile(w http.ResponseWriter, hostname string, a Account) {
	// The same address gives the same id, so a new profile replaces the old one.
	uuid := func(text string) string {
		sum := sha256.Sum256([]byte(text))
		return fmt.Sprintf("%X-%X-%X-%X-%X", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
	}
	w.Header().Set("Content-Type", "application/x-apple-aspen-config")
	w.Header().Set("Content-Disposition", `attachment; filename="mail.mobileconfig"`)
	render(w, profileXML, settings{
		Hostname: hostname, Address: a.Address, Name: a.Name, Password: a.Password, ID: uuid(a.Address), AccountID: uuid(a.Address + " account")})
}

// ThunderbirdAccount returns an account as Thunderbird for Android reads it
// from a QR code. The format is qr-code-format.md in its repository.
func ThunderbirdAccount(hostname string, a Account) (string, error) {
	const imap, smtp, tls, plain = 0, 0, 3, 1
	b, err := json.Marshal([]any{
		1, []int{1, 1},
		[]any{imap, hostname, 993, tls, plain, a.Address, "", a.Password},
		[]any{[]any{
			[]any{smtp, hostname, 465, tls, plain, a.Address, a.Password},
			[]string{a.Address, a.Name},
		}},
	})
	return string(b), err
}
