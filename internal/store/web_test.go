package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestThreads(t *testing.T) {
	a := account(t, newStore(t))
	for i := range 3 {
		deliver(t, a, fmt.Sprintf("Message-ID: <%d@x>", i), "Subject: s", "", "text")
	}
	deliver(t, a, "Message-ID: <r@x>", "References: <0@x>", "Subject: Re: s", "", "text")
	inbox, err := a.Mailbox(t.Context(), "INBOX")
	must(t, err)
	threads, err := a.Threads(t.Context(), inbox.ID, 2)
	must(t, err)
	if len(threads) != 2 {
		t.Fatalf("threads: %v", threads)
	}
	list, err := a.ThreadMessages(t.Context(), threads[:1])
	must(t, err)
	if len(list) != 2 || list[1].MessageID != "r@x" {
		t.Errorf("the thread with the newest message is not first: %+v", list)
	}
}

func TestDraft(t *testing.T) {
	a, ctx := account(t, newStore(t)), t.Context()
	draft := func(text string) string {
		return "Message-ID: <d@x>\r\nFrom: ann@example.org\r\nSubject: s\r\n\r\n" + text
	}
	first, err := a.SaveDraft(ctx, strings.NewReader(draft("one")))
	must(t, err)
	before, err := a.Messages(ctx, Drafts)
	must(t, err)
	second, err := a.SaveDraft(ctx, strings.NewReader(draft("two")))
	must(t, err)
	after, err := a.Messages(ctx, Drafts)
	must(t, err)
	// Neither IMAP nor JMAP allows a message to change, so it must be a new one.
	if first == second || len(after) != 1 || after[0].Preview != "two" || after[0].UID <= before[0].UID {
		t.Errorf("before %+v, after %+v", before, after)
	}
	if f, err := a.OpenBlob(before[0].Blob); err == nil {
		_ = f.Close()
		t.Error("the replaced draft is still on disk")
	}

	send := Submission{ID: "d", Copy: strings.NewReader(draft("two")), Message: strings.NewReader(draft("two")), Sender: "ann@example.org", Recipients: []string{"b@b.example"}, Draft: true}
	must(t, a.Submit(ctx, send))
	if list, err := a.Messages(ctx, Drafts); err != nil || len(list) != 0 {
		t.Errorf("drafts after sending: %v, %v", list, err)
	}
	send.Copy, send.Message = strings.NewReader(draft("two")), strings.NewReader(draft("two"))
	if err := a.Submit(ctx, send); !errors.Is(err, ErrSent) {
		t.Errorf("sent twice: %v", err)
	}
	if _, err := a.SaveDraft(ctx, strings.NewReader(draft("late"))); !errors.Is(err, ErrSent) {
		t.Errorf("saved after sending: %v", err)
	}
	if out, err := a.Outgoing(ctx); err != nil || len(out) != 1 {
		t.Errorf("queue: %v, %v", out, err)
	}
}

func TestSessions(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	account(t, s)
	password, err := s.ResetWebPassword(ctx, "ann@example.org")
	must(t, err)
	id, err := s.WebLogin(ctx, "ANN@example.org", password)
	must(t, err)
	device, err := s.AddPassword(ctx, "ann@example.org", "phone")
	must(t, err)
	for _, bad := range []string{"", "wrong", device} {
		if _, err := s.WebLogin(ctx, "ann@example.org", bad); !errors.Is(err, ErrLogin) {
			t.Errorf("password %q: %v", bad, err)
		}
	}
	token, expires, err := s.NewSession(ctx, id)
	must(t, err)
	if u, err := s.Session(ctx, token); err != nil || u.ID != id || time.Until(expires) < 24*time.Hour {
		t.Errorf("session: %+v, %v, %v", u, expires, err)
	}
	if err := s.SetWebPassword(ctx, id, "short"); !errors.Is(err, ErrShortPassword) {
		t.Error(err)
	}
	must(t, s.SetWebPassword(ctx, id, "a new password"))
	if _, err := s.Session(ctx, token); !errors.Is(err, ErrLogin) {
		t.Errorf("session after a new password: %v", err)
	}
}
