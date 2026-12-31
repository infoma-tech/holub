// Package monitor watches what the server needs from outside itself, such as DNS
// records, and keeps the history of its traffic.
package monitor

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	"blitiri.com.ar/go/spf"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/infoma-tech/holub/internal/config"
	"github.com/infoma-tech/holub/internal/metrics"
	"github.com/infoma-tech/holub/internal/smtp"
	"github.com/infoma-tech/holub/internal/store"
)

const (
	checkEvery = time.Hour
	saveEvery  = 30 * time.Second
	checkTime  = 15 * time.Second // for all lookups together
	// expiresSoon is when a renewal is clearly late: they happen a month before.
	expiresSoon = 14 * 24 * time.Hour
	lowSpace    = 0.1
)

// Queue is the outgoing mail.
type Queue interface {
	Waiting(ctx context.Context) (count int, oldest time.Time, err error)
}

type Monitor struct {
	Config   config.Config
	Store    *store.Store
	Log      *slog.Logger
	Resolver smtp.Resolver
	Metrics  *metrics.Metrics
	Queue    Queue
	// CertificateExpires is nil without TLS.
	CertificateExpires func() time.Time

	mu      sync.Mutex
	checks  []Check
	checked time.Time
}

type State int

const (
	Unknown State = iota // the lookup failed
	OK
	Problem
)

// The kinds of checks. All but the first are about a domain.
const (
	PTR   = "ptr"
	MX    = "mx"
	SPF   = "spf"
	DKIM  = "dkim"
	DMARC = "dmarc"
)

// DomainChecks are the kinds of checks that every domain gets.
var DomainChecks = []string{MX, SPF, DKIM, DMARC}

// Check is the result of looking at DNS as other servers do.
type Check struct {
	Kind    string
	Subject string // the domain, or the IP address for PTR
	State   State
	Found   string // what is there instead, or why the lookup failed
}

// Run checks and saves until ctx ends.
func (m *Monitor) Run(ctx context.Context) {
	m.Check(ctx)
	check, save := time.NewTicker(checkEvery), time.NewTicker(saveEvery)
	defer check.Stop()
	defer save.Stop()
	for {
		select {
		case <-check.C:
			m.Check(ctx)
		case <-save.C:
			m.Save(ctx)
		case <-ctx.Done():
			return
		}
	}
}

// Save writes the traffic so far to the history.
func (m *Monitor) Save(ctx context.Context) {
	list := m.Metrics.Take()
	if err := m.Store.AddTraffic(ctx, list); err != nil {
		m.Metrics.PutBack(list)
		m.Log.Error("save traffic", "err", err)
	}
}

// Checks returns the results of the last check, and when that was.
func (m *Monitor) Checks() ([]Check, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.checks, m.checked
}

// Check looks everything up again.
func (m *Monitor) Check(ctx context.Context) {
	domains, err := m.Store.Domains(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.Log.Error("list domains to check", "err", err)
		}
		return
	}
	lookups, cancel := context.WithTimeout(ctx, checkTime)
	defer cancel()
	list := make([]Check, len(m.Config.PublicIPs)+len(domains)*len(DomainChecks))
	var running sync.WaitGroup
	run := func(i int, kind, subject string, check func(context.Context, string) (bool, string, error)) {
		running.Go(func() {
			c := Check{Kind: kind, Subject: subject, State: Problem}
			ok, found, err := check(lookups, subject)
			var missing *net.DNSError
			switch {
			case errors.As(err, &missing) && missing.IsNotFound: // so nothing is there
			case err != nil:
				c.State, c.Found = Unknown, err.Error()
			case ok:
				c.State, c.Found = OK, found
			default:
				c.Found = found
			}
			list[i] = c
		})
	}
	i := 0
	for _, ip := range m.Config.PublicIPs {
		run(i, PTR, ip.String(), m.checkPTR)
		i++
	}
	for _, d := range domains {
		run(i, MX, d, m.checkMX)
		run(i+1, SPF, d, m.checkSPF)
		run(i+2, DKIM, d, m.checkDKIM)
		run(i+3, DMARC, d, m.checkDMARC)
		i += len(DomainChecks)
	}
	running.Wait()
	if ctx.Err() != nil {
		return // stopped, so the results mean nothing
	}
	m.report(list)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.checks, m.checked = list, time.Now()
}

// report logs what became wrong, and what is right again.
func (m *Monitor) report(list []Check) {
	before := map[[2]string]State{}
	old, _ := m.Checks()
	for _, c := range old {
		before[[2]string{c.Kind, c.Subject}] = c.State
	}
	for _, c := range list {
		was := before[[2]string{c.Kind, c.Subject}]
		switch {
		case c.State == Problem && was != Problem:
			m.Log.Warn("dns check failed", "check", c.Kind, "subject", c.Subject, "found", c.Found)
		case c.State == OK && was == Problem:
			m.Log.Info("dns check passes again", "check", c.Kind, "subject", c.Subject)
		}
	}
}

func (m *Monitor) checkPTR(ctx context.Context, ip string) (bool, string, error) {
	names, err := m.Resolver.LookupAddr(ctx, ip)
	for i, name := range names {
		names[i] = strings.TrimSuffix(name, ".")
		if strings.EqualFold(names[i], m.Config.Hostname) {
			return true, names[i], nil
		}
	}
	return false, strings.Join(names, ", "), err
}

func (m *Monitor) checkMX(ctx context.Context, domain string) (bool, string, error) {
	list, err := m.Resolver.LookupMX(ctx, domain)
	var hosts []string
	for _, mx := range list {
		host := strings.TrimSuffix(mx.Host, ".")
		if strings.EqualFold(host, m.Config.Hostname) {
			return true, host, nil
		}
		hosts = append(hosts, host)
	}
	return false, strings.Join(hosts, ", "), err
}

// checkSPF asks whether mail from every address of this server passes.
func (m *Monitor) checkSPF(ctx context.Context, domain string) (bool, string, error) {
	record, err := m.txt(ctx, domain, "v=spf1")
	if err != nil || record == "" {
		return false, "", err
	}
	for _, ip := range m.Config.PublicIPs {
		result, err := spf.CheckHostWithSender(net.IP(ip.AsSlice()), m.Config.Hostname, "postmaster@"+domain, spf.WithContext(ctx), spf.WithResolver(m.Resolver))
		if result == spf.TempError {
			return false, "", err
		} else if result != spf.Pass {
			return false, record, nil
		}
	}
	return true, record, nil
}

func (m *Monitor) checkDKIM(ctx context.Context, domain string) (bool, string, error) {
	keys, err := m.Store.DKIMKeys(ctx, domain)
	if err != nil {
		return false, "", err
	}
	var good, bad []string
	for _, k := range keys {
		want, err := smtp.DKIMRecord(k.Private.Public())
		if err != nil {
			return false, "", err
		}
		record, err := m.txt(ctx, k.Selector+"._domainkey."+domain, "v=DKIM1")
		var missing *net.DNSError
		if err != nil && !(errors.As(err, &missing) && missing.IsNotFound) {
			return false, "", err
		}
		if publicKey(record) == publicKey(want) {
			good = append(good, k.Selector)
		} else {
			bad = append(bad, k.Selector)
		}
	}
	if len(bad) > 0 {
		return false, strings.Join(bad, ", "), nil
	}
	return true, strings.Join(good, ", "), nil
}

// publicKey returns the p tag of a DKIM record.
func publicKey(record string) string {
	for tag := range strings.SplitSeq(record, ";") {
		if name, value, _ := strings.Cut(tag, "="); strings.TrimSpace(name) == "p" {
			return strings.Join(strings.Fields(value), "")
		}
	}
	return ""
}

func (m *Monitor) checkDMARC(ctx context.Context, domain string) (bool, string, error) {
	record, err := m.txt(ctx, "_dmarc."+domain, "v=DMARC1")
	return record != "", record, err
}

// txt returns the TXT record with the given start.
func (m *Monitor) txt(ctx context.Context, name, start string) (string, error) {
	list, err := m.Resolver.LookupTXT(ctx, name)
	for _, record := range list {
		if strings.HasPrefix(record, start) {
			return record, nil
		}
	}
	return "", err
}

// Server is the state of the server itself.
type Server struct {
	Waiting     int       // recipients in the queue
	Oldest      time.Time // since when the first waits
	Certificate time.Time // when it expires; zero without TLS
	Free, Size  uint64    // bytes on the volume with the data
}

func (s Server) CertificateLate() bool {
	return !s.Certificate.IsZero() && time.Until(s.Certificate) < expiresSoon
}

func (s Server) LowSpace() bool { return s.Size > 0 && float64(s.Free) < lowSpace*float64(s.Size) }

func (m *Monitor) Server(ctx context.Context) (Server, error) {
	var s Server
	var err error
	if s.Waiting, s.Oldest, err = m.Queue.Waiting(ctx); err != nil {
		return s, err
	}
	if m.CertificateExpires != nil {
		s.Certificate = m.CertificateExpires()
	}
	var volume syscall.Statfs_t
	if err := syscall.Statfs(m.Config.DataDir, &volume); err != nil {
		return s, err
	}
	block := uint64(volume.Bsize)
	s.Free, s.Size = volume.Bavail*block, volume.Blocks*block
	return s, nil
}

func describe(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("holub_"+name, help, labels, nil)
}

var (
	waitingDesc     = describe("queue_recipients", "Recipients who still have to get a message.")
	oldestDesc      = describe("queue_oldest_seconds", "How long the first message in the queue waits.")
	certificateDesc = describe("certificate_expiry_timestamp_seconds", "When the TLS certificate expires.")
	freeDesc        = describe("storage_free_bytes", "Free space on the volume with the data.")
	sizeDesc        = describe("storage_size_bytes", "Size of the volume with the data.")
	checkDesc       = describe("dns_check_ok", "Whether a DNS record is as other servers need it. Absent if the lookup failed.", "check", "subject")
)

// Register adds the state to the metrics.
func (m *Monitor) Register() { m.Metrics.Register(collector{m}) }

type collector struct{ *Monitor }

func (c collector) Describe(out chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{waitingDesc, oldestDesc, certificateDesc, freeDesc, sizeDesc, checkDesc} {
		out <- d
	}
}

func (c collector) Collect(out chan<- prometheus.Metric) {
	gauge := func(d *prometheus.Desc, value float64, labels ...string) {
		out <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, value, labels...)
	}
	checks, _ := c.Checks()
	for _, check := range checks {
		switch check.State {
		case OK:
			gauge(checkDesc, 1, check.Kind, check.Subject)
		case Problem:
			gauge(checkDesc, 0, check.Kind, check.Subject)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := c.Server(ctx)
	if err != nil {
		c.Log.Error("read the state for metrics", "err", err)
		return
	}
	age := 0.0
	if !s.Oldest.IsZero() {
		age = time.Since(s.Oldest).Seconds()
	}
	gauge(waitingDesc, float64(s.Waiting))
	gauge(oldestDesc, age)
	gauge(freeDesc, float64(s.Free))
	gauge(sizeDesc, float64(s.Size))
	if !s.Certificate.IsZero() {
		gauge(certificateDesc, float64(s.Certificate.Unix()))
	}
}
