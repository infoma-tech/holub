package store

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestFilters(t *testing.T) {
	a, ctx := account(t, newStore(t)), t.Context()
	id := func(path string) int64 {
		m, err := a.Mailbox(ctx, path)
		must(t, err)
		return m.ID
	}
	count := func(path string) int {
		s, err := a.MailboxStatus(ctx, id(path))
		must(t, err)
		return int(s.Messages)
	}
	must(t, a.CreateMailbox(ctx, "Рахунки"))
	must(t, a.CreateMailbox(ctx, "Other"))
	invoice := []string{"From: Shop <bill@shop.example>", "To: ann@example.org", "Subject: =?utf-8?B?0KDQsNGF0YPQvdC+0Lo=?= 7", "Content-Type: text/plain; charset=utf-8", "", "Сума 100 грн"}
	deliver(t, a, invoice...)

	for _, f := range []MailFilter{{}, {Sender: "x"}, {Seen: true}, {Sender: " ", Seen: true}} {
		if _, err := a.SaveFilter(ctx, f); !errors.Is(err, ErrEmptyFilter) {
			t.Errorf("%+v: %v", f, err)
		}
	}
	if _, err := a.SaveFilter(ctx, MailFilter{Sender: "x", Mailbox: 999}); !errors.Is(err, ErrNoMailbox) {
		t.Errorf("unknown mailbox: %v", err)
	}
	if _, err := a.SaveFilter(ctx, MailFilter{ID: 999, Sender: "x", Seen: true}); !errors.Is(err, ErrNoFilter) {
		t.Errorf("unknown filter: %v", err)
	}

	first, err := a.SaveFilter(ctx, MailFilter{Sender: "SHOP.example", Subject: "рахунок", Body: "сума", Mailbox: id("Рахунки"), Seen: true})
	must(t, err)
	_, err = a.SaveFilter(ctx, MailFilter{Recipients: "ann@", Sender: "shop", Mailbox: id("Other"), Flagged: true})
	must(t, err)

	deliver(t, a, invoice...)
	must(t, a.Deliver(ctx, Junk, lines(invoice...), time.Now()))
	deliver(t, a, "From: bill@shop.example", "To: ben@example.org", "Subject: hello", "", "x")
	if count("Рахунки") != 1 || count("Other") != 0 || count("Junk") != 1 || count("INBOX") != 2 {
		t.Errorf("sorted %d, second filter %d, junk %d, inbox %d", count("Рахунки"), count("Other"), count("Junk"), count("INBOX"))
	}
	entries, _, err := a.Entries(ctx, id("Рахунки"))
	must(t, err)
	if len(entries) != 1 || !slices.Equal(entries[0].Flags, []string{`\Flagged`, `\Seen`}) {
		t.Errorf("flags of both filters: %+v", entries)
	}

	n, err := a.ApplyFilter(ctx, first)
	must(t, err)
	if n != 1 || count("Рахунки") != 2 || count("INBOX") != 1 {
		t.Errorf("applied to %d, now %d and %d in the inbox", n, count("Рахунки"), count("INBOX"))
	}

	must(t, a.DeleteMailbox(ctx, "Рахунки"))
	list, err := a.Filters(ctx)
	must(t, err)
	if len(list) != 2 || list[0].Mailbox != 0 {
		t.Errorf("after deleting the mailbox: %+v", list)
	}
	must(t, a.DeleteFilter(ctx, list[1].ID))
	deliver(t, a, invoice...)
	if count("INBOX") != 2 {
		t.Errorf("%d in the inbox", count("INBOX"))
	}
}

func TestRetryAndCancelDelivery(t *testing.T) {
	a, ctx := account(t, newStore(t)), t.Context()
	must(t, a.Submit(ctx, Submission{ID: "s", Message: lines("Subject: x", "", "x"), Sender: "ann@example.org", Recipients: []string{"x@elsewhere.example"}}))
	out, err := a.Outgoing(ctx)
	must(t, err)
	id := out[0].ID
	both := func(want bool) {
		t.Helper()
		if ok, err := a.RetryNow(ctx, id); ok != want || err != nil {
			t.Errorf("retry: %v, %v", ok, err)
		}
		if ok, err := a.CancelDelivery(ctx, id); ok != want || err != nil {
			t.Errorf("cancel: %v, %v", ok, err)
		}
	}
	_, err = a.ClaimDeliveries(ctx, time.Now(), time.Hour)
	must(t, err)
	both(false) // an attempt is going on
	must(t, a.RetryDelivery(ctx, []int64{id}, time.Now().Add(time.Hour), "later"))
	both(true)
	both(false) // it is gone
}
