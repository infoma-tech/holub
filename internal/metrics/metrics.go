// Package metrics counts what the server does: for Prometheus, and by the hour
// for the administrators' pages.
package metrics

import (
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/infoma-tech/holub/internal/store"
)

// The kinds of events that are kept by the hour.
const (
	Received    = "received"
	Junk        = "junk"
	Refused     = "refused"
	Sent        = "sent"
	Delayed     = "delayed"
	Bounced     = "bounced"
	LoginFailed = "login_failed"
)

const namespace = "holub"

// Metrics may be nil. It then counts nothing, which tests make use of.
type Metrics struct {
	registry *prometheus.Registry

	received    *prometheus.CounterVec
	receiving   prometheus.Histogram
	submitted   *prometheus.CounterVec
	delivered   *prometheus.CounterVec
	delivering  *prometheus.HistogramVec
	logins      *prometheus.CounterVec
	connections *prometheus.GaugeVec
	accepted    *prometheus.CounterVec
	requests    *prometheus.CounterVec
	logged      *prometheus.CounterVec

	mu      sync.Mutex
	pending map[event]int64
}

type event struct {
	hour int64
	kind string
}

func New() *Metrics {
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: namespace, Name: name, Help: help}, labels)
	}
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		pending:  map[event]int64{},
		received: counter("messages_received_total", "Messages from other servers: delivered, junk, refused, or deferred for a later try. A refused recipient counts too.", "result"),
		receiving: prometheus.NewHistogram(prometheus.HistogramOpts{Namespace: namespace, Name: "message_receive_duration_seconds",
			Help: "Time to receive, check and store a message.", Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}}),
		submitted: counter("messages_submitted_total", "Messages that users sent, by the protocol.", "via"),
		delivered: counter("recipients_total", "Results of delivery attempts, for each recipient: sent, delayed or bounced.", "destination", "result"),
		delivering: prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: namespace, Name: "delivery_duration_seconds",
			Help: "Time of one delivery attempt.", Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300}}, []string{"destination"}),
		logins:      counter("logins_total", "Logins: ok or failed.", "service", "result"),
		connections: prometheus.NewGaugeVec(prometheus.GaugeOpts{Namespace: namespace, Name: "connections", Help: "Open connections."}, []string{"service"}),
		accepted:    counter("connections_total", "Accepted connections.", "service"),
		requests:    counter("http_requests_total", "HTTP requests by class of the status, such as 2xx.", "status"),
		logged:      counter("log_records_total", "Lines in the log.", "level"),
	}
	m.registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.received, m.receiving, m.submitted, m.delivered, m.delivering, m.logins, m.connections, m.accepted, m.requests, m.logged)
	// Alerts need these from the start, not from the first failure on.
	for _, result := range []string{"delivered", "junk", "refused", "deferred"} {
		m.received.WithLabelValues(result)
	}
	for _, destination := range []string{"local", "remote"} {
		for _, result := range []string{Sent, Delayed, Bounced} {
			m.delivered.WithLabelValues(destination, result)
		}
	}
	for _, level := range []slog.Level{slog.LevelWarn, slog.LevelError} {
		m.logged.WithLabelValues(levelName(level))
	}
	return m
}

// Register adds a collector of another package.
func (m *Metrics) Register(c prometheus.Collector) { m.registry.MustRegister(c) }

// Handler answers Prometheus.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{Registry: m.registry})
}

func (m *Metrics) count(kind string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending[event{at.Truncate(time.Hour).Unix(), kind}]++
}

// Take returns the events since the last call. The caller has to save them.
func (m *Metrics) Take() []store.Traffic {
	m.mu.Lock()
	defer m.mu.Unlock()
	var list []store.Traffic
	for e, n := range m.pending {
		list = append(list, store.Traffic{Hour: time.Unix(e.hour, 0), Event: e.kind, Count: n})
	}
	clear(m.pending)
	return list
}

// PutBack undoes Take, after saving failed.
func (m *Metrics) PutBack(list []store.Traffic) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range list {
		m.pending[event{t.Hour.Unix(), t.Event}] += t.Count
	}
}

// Delivered counts a message that arrived and was stored.
func (m *Metrics) Delivered(junk bool, took time.Duration) {
	if m == nil {
		return
	}
	result, kind := "delivered", Received
	if junk {
		result, kind = "junk", Junk
	}
	m.received.WithLabelValues(result).Inc()
	m.receiving.Observe(took.Seconds())
	m.count(kind, time.Now())
}

// NotAccepted counts a message or a recipient that was turned away: for good, or
// because of a problem here that makes the sender try again.
func (m *Metrics) NotAccepted(forGood bool) {
	if m == nil {
		return
	}
	if !forGood {
		m.received.WithLabelValues("deferred").Inc()
		return
	}
	m.received.WithLabelValues("refused").Inc()
	m.count(Refused, time.Now())
}

// Submitted counts a message of a user.
func (m *Metrics) Submitted(via string) {
	if m != nil {
		m.submitted.WithLabelValues(via).Inc()
	}
}

// Attempt measures one delivery attempt.
func (m *Metrics) Attempt(local bool, took time.Duration) {
	if m != nil {
		m.delivering.WithLabelValues(destination(local)).Observe(took.Seconds())
	}
}

// Recipient counts what an attempt meant for one recipient: Sent, Delayed or
// Bounced.
func (m *Metrics) Recipient(local bool, result string) {
	if m == nil {
		return
	}
	m.delivered.WithLabelValues(destination(local), result).Inc()
	m.count(result, time.Now())
}

func destination(local bool) string {
	if local {
		return "local"
	}
	return "remote"
}

// Login counts a login to a service.
func (m *Metrics) Login(service string, ok bool) {
	if m == nil {
		return
	}
	if ok {
		m.logins.WithLabelValues(service, "ok").Inc()
		return
	}
	m.logins.WithLabelValues(service, "failed").Inc()
	m.count(LoginFailed, time.Now())
}

// Logged counts a line of the log.
func (m *Metrics) Logged(level slog.Level) {
	if m != nil {
		m.logged.WithLabelValues(levelName(level)).Inc()
	}
}

func levelName(level slog.Level) string {
	switch {
	case level >= slog.LevelError:
		return "error"
	case level >= slog.LevelWarn:
		return "warn"
	case level >= slog.LevelInfo:
		return "info"
	}
	return "debug"
}

// Listener counts the connections of a service.
func (m *Metrics) Listener(service string, ln net.Listener) net.Listener {
	return listener{ln, m.connections.WithLabelValues(service), m.accepted.WithLabelValues(service)}
}

type listener struct {
	net.Listener
	open  prometheus.Gauge
	total prometheus.Counter
}

func (l listener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.open.Inc()
	l.total.Inc()
	return &conn{Conn: c, closed: sync.OnceFunc(l.open.Dec)}, nil
}

type conn struct {
	net.Conn
	closed func()
}

func (c *conn) Close() error {
	c.closed()
	return c.Conn.Close()
}

// HTTP counts the requests that next answers.
func (m *Metrics) HTTP(next http.Handler) http.Handler {
	if m == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := &statusWriter{ResponseWriter: w, class: "2xx"}
		defer func() { m.requests.WithLabelValues(s.class).Inc() }()
		next.ServeHTTP(s, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	class string
}

func (w *statusWriter) WriteHeader(status int) {
	if status >= 200 && status < 600 {
		w.class = string(rune('0'+status/100)) + "xx"
	}
	w.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController reach the connection.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
