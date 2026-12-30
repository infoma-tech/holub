package journal

import (
	"log/slog"
	"strings"
	"testing"
)

func TestJournal(t *testing.T) {
	var out strings.Builder
	j := New()
	changed, stop := j.Watch()
	defer stop()
	log := slog.New(j.Handler(slog.NewTextHandler(&out, nil)))

	log.Debug("not shown")
	log.With("account", 1).WithGroup("mail").Info("message sent", "to", []string{"ann@example.org", "ben@example.org"}, "reply", "", "err", "a\nb")
	select {
	case <-changed:
	default:
		t.Error("the watcher heard nothing")
	}
	lines, count := j.Lines()
	if len(lines) != 1 || count != 1 {
		t.Fatalf("got %d lines, count %d", len(lines), count)
	}
	if want := "account=1 mail.to=ann@example.org, ben@example.org mail.err=a b"; lines[0].Details != want {
		t.Errorf("got %q, want %q", lines[0].Details, want)
	}
	if !strings.Contains(out.String(), "message sent") {
		t.Error("the line is missing in the real log")
	}

	for range size {
		log.Info("next", "text", strings.Repeat("я", maxDetail))
	}
	lines, count = j.Lines()
	if len(lines) != size || count != size+1 || lines[size-1].Message != "next" {
		t.Errorf("got %d lines, count %d, oldest %q", len(lines), count, lines[len(lines)-1].Message)
	}
	if n := len(lines[0].Details); n > maxDetail+len("…") {
		t.Errorf("a line has %d bytes", n)
	}
}
