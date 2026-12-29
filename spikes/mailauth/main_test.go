package main

import (
	"bytes"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/mjl-/mox/dns"
)

// testdata/signed.eml was signed with dkimpy, an implementation unrelated to
// mox, using an RSA and an Ed25519 key.
func TestCheck(t *testing.T) {
	signed := read(t, "signed.eml")
	resolver := dns.MockResolver{TXT: map[string][]string{
		"example.org.":                {"v=spf1 ip4:192.0.2.1 -all"},
		"_dmarc.example.org.":         {"v=DMARC1; p=reject"},
		"rsa._domainkey.example.org.": {string(bytes.TrimSpace(read(t, "rsa.txt")))},
		"ed._domainkey.example.org.":  {string(bytes.TrimSpace(read(t, "ed.txt")))},
		"example.com.":                {"v=spf1 ip4:198.51.100.7 -all"},
	}}
	own := envelope{ip: net.ParseIP("192.0.2.1"), helo: "mail.example.org", from: "ann@example.org"}
	list := envelope{ip: net.ParseIP("198.51.100.7"), helo: "mail.example.com", from: "list@example.com"}
	changed := bytes.Replace(signed, []byte("noon"), []byte("nine"), 1)

	for _, tt := range []struct {
		name   string
		env    envelope
		raw    []byte
		spf    string
		dkim   string
		dmarc  string
		reject bool
	}{
		{"sent directly", own, signed, "pass", "pass", "pass", false},
		{"forwarded by a list, body intact", list, signed, "pass", "pass", "pass", false},
		{"body changed, sent from own server", own, changed, "pass", "fail", "pass", false},
		{"body changed, sent from elsewhere", list, changed, "pass", "fail", "fail", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := check(t.Context(), resolver, tt.env, tt.raw)
			if err != nil {
				t.Fatal(err)
			}
			if got.spf != tt.spf || got.dmarc != tt.dmarc || got.reject != tt.reject {
				t.Errorf("got %v, want spf=%s dmarc=%s reject=%t", got, tt.spf, tt.dmarc, tt.reject)
			}
			if len(got.dkim) != 2 {
				t.Fatalf("got %d DKIM results, want 2: %v", len(got.dkim), got.dkim)
			}
			for _, d := range got.dkim {
				if !strings.HasPrefix(d, tt.dkim+" ") {
					t.Errorf("dkim: got %q, want %s", d, tt.dkim)
				}
			}
		})
	}
}

func read(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
