package monitor

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/infoma-tech/holub/internal/config"
	"github.com/infoma-tech/holub/internal/metrics"
	"github.com/infoma-tech/holub/internal/smtp"
	"github.com/infoma-tech/holub/internal/store"
)

type dns struct {
	txt    map[string][]string
	mx     map[string]string
	ptr    []string
	broken string // lookups of this name fail
}

func (d dns) answer(name string, found bool) error {
	switch {
	case name == d.broken:
		return errors.New("timeout")
	case !found:
		return &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return nil
}

func (d dns) LookupTXT(_ context.Context, name string) ([]string, error) {
	return d.txt[name], d.answer(name, d.txt[name] != nil)
}

func (d dns) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	if d.mx[name] == "" {
		return nil, d.answer(name, false)
	}
	return []*net.MX{{Host: d.mx[name]}}, nil
}

func (d dns) LookupIPAddr(_ context.Context, name string) ([]net.IPAddr, error) {
	return nil, d.answer(name, false)
}

func (d dns) LookupAddr(_ context.Context, ip string) ([]string, error) {
	return d.ptr, d.answer(ip, d.ptr != nil)
}

type queue struct{}

func (queue) Waiting(context.Context) (int, time.Time, error) {
	return 3, time.Now().Add(-time.Hour), nil
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestMonitor(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	st, err := store.Open(ctx, dir)
	check(t, err)
	defer func() { check(t, st.Close()) }()
	check(t, st.AddDomain(ctx, "example.org"))
	check(t, st.AddDomain(ctx, "example.net"))

	good := dns{
		txt: map[string][]string{
			"example.org":        {"something else", "v=spf1 ip4:192.0.2.1 -all"},
			"_dmarc.example.org": {"v=DMARC1; p=reject"},
			"example.net":        {"v=spf1 ip4:192.0.2.99 -all"},
		},
		mx:     map[string]string{"example.org": "MX.example.org.", "example.net": "old.example.net."},
		ptr:    []string{"mx.example.org."},
		broken: "_dmarc.example.net",
	}
	keys, err := st.DKIMKeys(ctx, "example.org")
	check(t, err)
	for _, k := range keys {
		record, err := smtp.DKIMRecord(k.Private.Public())
		check(t, err)
		// Spaces in a key are allowed, and some panels add them.
		good.txt[k.Selector+"._domainkey.example.org"] = []string{record[:60] + " " + record[60:]}
	}

	m := &Monitor{
		Config: config.Config{Hostname: "mx.example.org", DataDir: dir, PublicIPs: []netip.Addr{netip.MustParseAddr("192.0.2.1")}},
		Store:  st, Log: slog.New(slog.DiscardHandler), Resolver: good, Metrics: metrics.New(), Queue: queue{},
		CertificateExpires: func() time.Time { return time.Unix(2000000000, 0) },
	}
	m.Register()
	m.Check(ctx)
	got, _ := m.Checks()
	want := map[[2]string]Check{
		{PTR, "192.0.2.1"}:     {State: OK, Found: "mx.example.org"},
		{MX, "example.org"}:    {State: OK, Found: "MX.example.org"},
		{SPF, "example.org"}:   {State: OK, Found: "v=spf1 ip4:192.0.2.1 -all"},
		{DKIM, "example.org"}:  {State: OK, Found: "ed1, rsa1"},
		{DMARC, "example.org"}: {State: OK, Found: "v=DMARC1; p=reject"},
		{MX, "example.net"}:    {State: Problem, Found: "old.example.net"},
		{SPF, "example.net"}:   {State: Problem, Found: "v=spf1 ip4:192.0.2.99 -all"},
		{DKIM, "example.net"}:  {State: Problem, Found: "ed1, rsa1"},
		{DMARC, "example.net"}: {State: Unknown, Found: "timeout"},
	}
	if len(got) != len(want) {
		t.Errorf("%d checks", len(got))
	}
	for _, c := range got {
		w := want[[2]string{c.Kind, c.Subject}]
		if c.State != w.State || c.Found != w.Found {
			t.Errorf("%s %s: %v %q, want %v %q", c.Kind, c.Subject, c.State, c.Found, w.State, w.Found)
		}
	}

	answer := httptest.NewRecorder()
	m.Metrics.Handler().ServeHTTP(answer, httptest.NewRequest("GET", "/metrics", nil))
	page := answer.Body.String()
	for _, line := range []string{
		`holub_dns_check_ok{check="ptr",subject="192.0.2.1"} 1`,
		`holub_dns_check_ok{check="mx",subject="example.net"} 0`,
		"holub_queue_recipients 3", "holub_queue_oldest_seconds 36", "holub_certificate_expiry_timestamp_seconds 2e+09", "holub_storage_free_bytes ",
	} {
		if !strings.Contains(page, line) {
			t.Errorf("no %s in the metrics", line)
		}
	}
	if strings.Contains(page, `check="dmarc",subject="example.net"`) {
		t.Error("a failed lookup has a result")
	}

	m.Resolver = dns{}
	m.Check(ctx)
	if got, _ := m.Checks(); got[0].State != Problem || got[0].Found != "" {
		t.Errorf("no PTR record: %+v", got[0])
	}
}

func TestSave(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, t.TempDir())
	check(t, err)
	m := &Monitor{Store: st, Log: slog.New(slog.DiscardHandler), Metrics: metrics.New()}
	m.Metrics.Delivered(false, time.Second)
	m.Save(ctx)
	m.Metrics.Delivered(false, time.Second)
	m.Save(ctx)
	list, err := st.Traffic(ctx, time.Unix(0, 0))
	check(t, err)
	var n int64
	for _, e := range list { // the hour may change in between
		n += e.Count
	}
	if n != 2 {
		t.Errorf("saved %v", list)
	}
	check(t, st.Close())
	m.Metrics.Delivered(false, time.Second)
	m.Save(ctx) // fails
	if left := m.Metrics.Take(); len(left) != 1 || left[0].Count != 1 {
		t.Errorf("left after a failure: %v", left)
	}
}
