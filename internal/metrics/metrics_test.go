package metrics

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestMetrics(t *testing.T) {
	m := New()
	m.Delivered(true, time.Second)
	m.NotAccepted(true)
	m.NotAccepted(false)
	m.Submitted("smtp")
	m.Attempt(false, time.Second)
	m.Recipient(false, Bounced)
	m.Login("imap", false)
	m.Logged(slog.LevelError)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: m.HTTP(http.NotFoundHandler())}
	go func() { _ = server.Serve(m.Listener("http", ln)) }()
	r, err := http.Get("http://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if n := testutil.ToFloat64(m.connections.WithLabelValues("http")); n != 1 {
		t.Errorf("%v connections", n)
	}
	_ = server.Close()
	if n := testutil.ToFloat64(m.connections.WithLabelValues("http")); n != 0 {
		t.Errorf("%v connections after closing", n)
	}

	answer := httptest.NewRecorder()
	m.Handler().ServeHTTP(answer, httptest.NewRequest("GET", "/metrics", nil))
	b, _ := io.ReadAll(answer.Body)
	for _, line := range []string{
		`holub_messages_received_total{result="junk"} 1`, `holub_messages_received_total{result="refused"} 1`,
		`holub_messages_received_total{result="deferred"} 1`, `holub_messages_received_total{result="delivered"} 0`,
		`holub_recipients_total{destination="remote",result="bounced"} 1`, `holub_logins_total{result="failed",service="imap"} 1`,
		`holub_log_records_total{level="error"} 1`, `holub_http_requests_total{status="4xx"} 1`,
		`holub_delivery_duration_seconds_count{destination="remote"} 1`, "go_goroutines ",
	} {
		if !strings.Contains(string(b), line) {
			t.Errorf("no %s", line)
		}
	}
	kinds := map[string]int64{}
	for _, e := range m.Take() {
		kinds[e.Event] += e.Count
	}
	if len(kinds) != 4 || kinds[Junk] != 1 || kinds[Refused] != 1 || kinds[Bounced] != 1 || kinds[LoginFailed] != 1 {
		t.Errorf("history: %v", kinds)
	}
	if left := m.Take(); left != nil {
		t.Errorf("taken twice: %v", left)
	}

	strict := prometheus.NewPedanticRegistry()
	for _, c := range []prometheus.Collector{m.received, m.receiving, m.submitted, m.delivered, m.delivering, m.logins, m.connections, m.accepted, m.requests, m.logged} {
		strict.MustRegister(c)
	}
	if problems, err := testutil.GatherAndLint(strict); err != nil || len(problems) > 0 {
		t.Errorf("lint: %v %v", problems, err)
	}
}

func TestNil(t *testing.T) {
	var m *Metrics
	m.Delivered(false, 0)
	m.NotAccepted(true)
	m.Submitted("smtp")
	m.Attempt(true, 0)
	m.Recipient(true, Sent)
	m.Login("web", true)
	m.Logged(slog.LevelInfo)
	if m.HTTP(http.NotFoundHandler()) == nil {
		t.Error("no handler")
	}
}
