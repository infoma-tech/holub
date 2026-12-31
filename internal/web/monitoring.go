package web

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/infoma-tech/holub/internal/metrics"
	"github.com/infoma-tech/holub/internal/monitor"
	"github.com/infoma-tech/holub/internal/store"
)

// maxBounces is how many undelivered messages are listed.
const maxBounces = 50

// span is a part of the history: an hour or a day.
type span struct {
	Start  time.Time
	Counts map[string]int64 // by kind of event
}

func (s span) sum(kinds ...string) (n int64) {
	for _, k := range kinds {
		n += s.Counts[k]
	}
	return n
}

// incoming and outgoing are what the charts show.
var (
	incoming = []string{metrics.Received, metrics.Junk}
	outgoing = []string{metrics.Sent}
)

// spans divides the time until now into the last 24 hours or the last 30 days of
// the user's calendar.
func spans(ctx context.Context, now time.Time, month bool) []span {
	now = local(ctx, now)
	var out []span
	if month {
		for back := 29; back >= 0; back-- {
			out = append(out, span{Start: time.Date(now.Year(), now.Month(), now.Day()-back, 0, 0, 0, 0, now.Location())})
		}
	} else {
		for back := 23; back >= 0; back-- {
			out = append(out, span{Start: now.Truncate(time.Hour).Add(-time.Duration(back) * time.Hour)})
		}
	}
	for i := range out {
		out[i].Counts = map[string]int64{}
	}
	return out
}

// fill adds each count to the last span that starts before it.
func fill(list []span, traffic []store.Traffic) {
	i := 0
	for _, t := range traffic { // oldest first
		for i+1 < len(list) && !list[i+1].Start.After(t.Hour) {
			i++
		}
		list[i].Counts[t.Event] += t.Count
	}
}

func total(list []span, kinds ...string) (n int64) {
	for _, s := range list {
		n += s.sum(kinds...)
	}
	return n
}

// The size of a chart, in the units of its picture.
const (
	chartWidth  = 480
	chartHeight = 120
)

type bar struct {
	X, Width float64 // of the whole slot, which reacts to the mouse
	Path     string  // of the bar; empty for nothing
	Text     string
}

type chart struct {
	Bars []bar
	Peak int64
}

func newChart(ctx context.Context, list []span, month bool, kinds []string) chart {
	var c chart
	for _, s := range list {
		c.Peak = max(c.Peak, s.sum(kinds...))
	}
	slot := chartWidth / float64(len(list))
	for i, s := range list {
		n := s.sum(kinds...)
		b := bar{X: float64(i) * slot, Width: slot, Text: fmt.Sprintf("%s: %d", spanName(ctx, s.Start, month), n)}
		if n > 0 {
			height := math.Max(4, float64(n)/float64(c.Peak)*(chartHeight-4))
			left, right, top := b.X+1, b.X+slot-1, chartHeight-height
			b.Path = fmt.Sprintf("M%.1f %dV%.1fq0 -3 3 -3H%.1fq3 0 3 3V%dZ", left, chartHeight, top+3, right-3, chartHeight)
		}
		c.Bars = append(c.Bars, b)
	}
	return c
}

func spanName(ctx context.Context, start time.Time, month bool) string {
	if month {
		return tr(ctx, start.Format("Jan 2"), fmt.Sprintf("%d %s", start.Day(), months[start.Month()-1]))
	}
	return start.Format("15:04")
}

// finding is a line in the table of checks.
type finding struct {
	What   string
	State  monitor.State
	Detail string
	Href   string // where the right value is
}

func findings(ctx context.Context, checks []monitor.Check, s monitor.Server, hostname string) []finding {
	var out []finding
	good := map[string][]string{} // by domain
	var domains []string
	for _, c := range checks {
		if c.Kind == monitor.PTR {
			f := finding{What: tr(ctx, "Reverse DNS of ", "Зворотний DNS для ") + c.Subject, State: c.State, Detail: c.Found}
			if c.State == monitor.Problem {
				f.Detail = tr(ctx, "Gmail and others refuse mail because of this. Ask the owner of the address, usually your provider, for the PTR record ",
					"Через це Gmail та інші відхиляють листи. Попросіть власника адреси, зазвичай провайдера, додати PTR-запис ") + hostname + "." + instead(ctx, c.Found)
			}
			out = append(out, f)
			continue
		}
		if _, ok := good[c.Subject]; !ok {
			good[c.Subject] = nil
			domains = append(domains, c.Subject)
		}
		if c.State == monitor.OK {
			good[c.Subject] = append(good[c.Subject], strings.ToUpper(c.Kind))
		}
	}
	if !s.Certificate.IsZero() {
		f := finding{What: tr(ctx, "TLS certificate", "Сертифікат TLS"), State: monitor.OK, Detail: tr(ctx, "valid until ", "дійсний до ") + longTime(ctx, s.Certificate)}
		if s.CertificateLate() {
			f.State = monitor.Problem
			f.Detail += tr(ctx, ". It should have been renewed by now.", ". Його вже мало бути поновлено.")
		}
		out = append(out, f)
	}
	if s.Size > 0 {
		f := finding{What: tr(ctx, "Storage", "Сховище"), State: monitor.OK,
			Detail: fmt.Sprintf(tr(ctx, "%s of %s free", "вільно %s із %s"), size(int64(s.Free)), size(int64(s.Size)))}
		if s.LowSpace() {
			f.State = monitor.Problem
		}
		out = append(out, f)
	}
	for _, d := range domains {
		href := "/admin/domains/" + d
		for _, c := range checks {
			if c.Subject == d && c.State != monitor.OK {
				out = append(out, finding{What: d + ": " + strings.ToUpper(c.Kind), State: c.State, Detail: advice(ctx, c), Href: href})
			}
		}
		if len(good[d]) > 0 {
			out = append(out, finding{What: d + ": " + strings.Join(good[d], ", "), State: monitor.OK})
		}
	}
	return out
}

func instead(ctx context.Context, found string) string {
	if found == "" {
		return ""
	}
	return tr(ctx, " Now: ", " Зараз: ") + found
}

func advice(ctx context.Context, c monitor.Check) string {
	if c.State == monitor.Unknown {
		return c.Found
	}
	switch c.Kind {
	case monitor.MX:
		return tr(ctx, "Mail for the domain does not come here.", "Пошта домену йде не сюди.") + instead(ctx, c.Found)
	case monitor.SPF:
		return tr(ctx, "The record does not allow the address of this server.", "Запис не дозволяє адресу цього сервера.") + instead(ctx, c.Found)
	case monitor.DKIM:
		return tr(ctx, "Signatures cannot be checked. Missing or different: ", "Підписи не можна перевірити. Немає або відрізняється: ") + c.Found
	case monitor.DMARC:
		return tr(ctx, "There is no record.", "Запису немає.")
	}
	return c.Found
}

func (r *request) monitoring() error {
	m := r.h.Monitor
	count := r.h.Journal.Count() // the page follows the log, which tells of every event
	r.log = &count
	m.Save(r.ctx) // the last events too
	month := r.FormValue("period") == "month"
	p := monitoringProps{Month: month, Spans: spans(r.ctx, time.Now(), month)}
	traffic, err := r.h.Store.Traffic(r.ctx, p.Spans[0].Start)
	if err != nil {
		return err
	}
	fill(p.Spans, traffic)
	if p.Bounces, err = r.h.Store.Bounces(r.ctx, p.Spans[0].Start, maxBounces); err != nil {
		return err
	}
	if p.Server, err = m.Server(r.ctx); err != nil {
		return err
	}
	var checks []monitor.Check
	checks, p.Checked = m.Checks()
	p.Findings = findings(r.ctx, checks, p.Server, r.h.Config.Hostname)
	return r.page(tr(r.ctx, "Monitoring", "Моніторинг"), monitoringPage(p))
}

func (r *request) checkNow() error {
	r.h.Monitor.Check(r.ctx)
	return r.done("/admin/monitoring", tr(r.ctx, "Checked", "Перевірено"))
}
