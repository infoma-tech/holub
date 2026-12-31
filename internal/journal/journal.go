// Package journal keeps the newest lines of the log in memory, so that the web
// interface can show what the server does. The log itself goes on as before.
package journal

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	size      = 500  // lines
	maxDetail = 1000 // bytes; what strangers send can be long
)

type Line struct {
	Time    time.Time
	Level   slog.Level
	Message string
	Details string // the attributes, as in key=value
}

type Journal struct {
	// Seen, if set, is told about every line.
	Seen func(slog.Level)

	mu       sync.Mutex
	lines    []Line
	count    int64
	watchers map[chan struct{}]struct{}
}

func New() *Journal { return &Journal{watchers: map[chan struct{}]struct{}{}} }

// Lines returns the lines, newest first, and how many there have been in all.
func (j *Journal) Lines() ([]Line, int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	list := slices.Clone(j.lines)
	slices.Reverse(list)
	return list, j.count
}

// Count grows with every line.
func (j *Journal) Count() int64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.count
}

// Watch returns a channel that gets a value after new lines.
func (j *Journal) Watch() (changed <-chan struct{}, stop func()) {
	c := make(chan struct{}, 1)
	j.mu.Lock()
	defer j.mu.Unlock()
	j.watchers[c] = struct{}{}
	return c, func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		delete(j.watchers, c)
	}
}

func (j *Journal) add(l Line) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.lines) == size {
		j.lines = slices.Delete(j.lines, 0, 1)
	}
	j.lines = append(j.lines, l)
	j.count++
	for c := range j.watchers {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// Handler passes records on to next and keeps them here too.
func (j *Journal) Handler(next slog.Handler) slog.Handler { return handler{journal: j, next: next} }

type handler struct {
	journal *Journal
	next    slog.Handler
	details string // of With
	prefix  string // of WithGroup
}

func (h handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h handler) Handle(ctx context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(h.details)
	r.Attrs(func(a slog.Attr) bool {
		write(&b, h.prefix, a)
		return true
	})
	details := b.String()
	if len(details) > maxDetail {
		details = strings.ToValidUTF8(details[:maxDetail], "") + "…"
	}
	if h.journal.Seen != nil {
		h.journal.Seen(r.Level)
	}
	h.journal.add(Line{Time: r.Time, Level: r.Level, Message: r.Message, Details: details})
	return h.next.Handle(ctx, r)
}

func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	var b strings.Builder
	b.WriteString(h.details)
	for _, a := range attrs {
		write(&b, h.prefix, a)
	}
	h.details = b.String()
	h.next = h.next.WithAttrs(attrs)
	return h
}

func (h handler) WithGroup(name string) slog.Handler {
	h.next = h.next.WithGroup(name)
	if name != "" {
		h.prefix += name + "."
	}
	return h
}

func write(b *strings.Builder, prefix string, a slog.Attr) {
	value := a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if value.Kind() == slog.KindGroup {
		if a.Key != "" {
			prefix += a.Key + "."
		}
		for _, inner := range value.Group() {
			write(b, prefix, inner)
		}
		return
	}
	text := value.String()
	if list, ok := value.Any().([]string); ok {
		text = strings.Join(list, ", ")
	}
	if text == "" {
		return
	}
	if b.Len() > 0 {
		b.WriteString(" ")
	}
	fmt.Fprintf(b, "%s%s=%s", prefix, a.Key, strings.Join(strings.Fields(text), " "))
}
