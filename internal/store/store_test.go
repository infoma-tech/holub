package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// account creates ann@example.org and returns her account.
func account(t *testing.T, s *Store) *Account {
	t.Helper()
	must(t, s.AddDomain(t.Context(), "example.org"))
	must(t, s.AddAccount(t.Context(), "ann@example.org"))
	id, err := s.Lookup(t.Context(), "ann@example.org")
	must(t, err)
	a, release, err := s.Account(t.Context(), id)
	must(t, err)
	t.Cleanup(release)
	return a
}

func deliver(t *testing.T, a *Account, lines ...string) {
	t.Helper()
	must(t, a.Deliver(t.Context(), Inbox, strings.NewReader(strings.Join(lines, "\r\n")), time.Unix(1_800_000_000, 0)))
}

func lines(list ...string) io.Reader { return strings.NewReader(strings.Join(list, "\r\n")) }

func TestLookup(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	must(t, s.AddDomain(ctx, "Example.org"))
	must(t, s.AddDomain(ctx, "пошта.example"))
	must(t, s.AddDomain(ctx, "empty.example"))
	must(t, s.AddAccount(ctx, "ann@example.org"))
	must(t, s.AddAccount(ctx, "bob@example.org"))
	must(t, s.AddAlias(ctx, "sales@example.org", "bob@example.org"))
	must(t, s.AddAlias(ctx, "ann@пошта.example", "ann@example.org"))
	must(t, s.AddAlias(ctx, "ann+bob@example.org", "bob@example.org"))
	const ann, bob = 1, 2

	for _, tt := range []struct {
		address string
		id      int64
		err     error
	}{
		{"ann@example.org", ann, nil},
		{"ANN@EXAMPLE.ORG", ann, nil},
		{"ann+shop@example.org", ann, nil},
		{"ann+bob@example.org", bob, nil}, // a full match wins
		{"sales@example.org", bob, nil},
		{"ann@xn--80a1acn3a.example", ann, nil},
		{"postmaster@example.org", ann, nil},
		{"postmaster@empty.example", 0, ErrNoAddress},
		{"carol@example.org", 0, ErrNoAddress},
		{"ann@example.com", 0, ErrNoDomain},
	} {
		id, err := s.Lookup(ctx, tt.address)
		if id != tt.id || !errors.Is(err, tt.err) {
			t.Errorf("Lookup(%s) = %d, %v; want %d, %v", tt.address, id, err, tt.id, tt.err)
		}
	}

	for name, err := range map[string]error{
		"domain":           s.AddDomain(ctx, "example.org"),
		"account":          s.AddAccount(ctx, "ann@example.org"),
		"account as alias": s.AddAccount(ctx, "sales@example.org"),
		"alias":            s.AddAlias(ctx, "ann@example.org", "bob@example.org"),
	} {
		if !errors.Is(err, ErrExists) {
			t.Errorf("adding %s twice: got %v, want ErrExists", name, err)
		}
	}
	if err := s.RemoveAlias(ctx, "ann@example.org"); !errors.Is(err, ErrNoAddress) {
		t.Errorf("removing a main address: got %v, want ErrNoAddress", err)
	}
	must(t, s.RemoveAlias(ctx, "sales@example.org"))
	if _, err := s.Lookup(ctx, "sales@example.org"); !errors.Is(err, ErrNoAddress) {
		t.Errorf("removed alias: got %v, want ErrNoAddress", err)
	}
}

func TestDeliver(t *testing.T) {
	a := account(t, newStore(t))
	deliver(t, a,
		"From: =?utf-8?B?0J7Qu9C10L3QsA==?= <olena@example.com>",
		"To: ann@example.org",
		"Subject: =?koi8-u?B?+tXT1NKm3g==?=",
		"Message-ID: <1@example.com>",
		"Content-Type: multipart/alternative; boundary=b",
		"", "--b",
		"Content-Type: text/plain; charset=utf-8", "", "Зустрічаємось опівдні", "--b",
		"Content-Type: text/html", "", "<p>markup</p>", "--b--", "")
	deliver(t, a, "From: ann@example.org", "Subject: Re: lunch", "Message-ID: <2@example.org>", "In-Reply-To: <1@example.com>", "", "ok")
	deliver(t, a, "From: x@example.com", "Subject: other", "Content-Type: text/html", "", "<style>.hidden{}</style><b>Visible</b> words")
	deliver(t, a, "not a message at all")

	list, err := a.Messages(t.Context(), Inbox)
	must(t, err)
	if len(list) != 4 {
		t.Fatalf("got %d messages, want 4", len(list))
	}
	first, reply, other := list[0], list[1], list[2]
	if first.Subject != "Зустріч" || first.Sender != "Олена <olena@example.com>" {
		t.Errorf("headers: got %q from %q", first.Subject, first.Sender)
	}
	if first.UID != 1 || reply.UID != 2 {
		t.Errorf("uids: got %d, %d", first.UID, reply.UID)
	}
	if reply.Thread != first.Thread || other.Thread == first.Thread {
		t.Errorf("threads: got %d, reply %d, other %d", first.Thread, reply.Thread, other.Thread)
	}

	for query, want := range map[string]int64{
		"зустріч":           first.ID, // case does not matter
		"опівд":             first.ID, // an incomplete last word
		"olena@example.com": first.ID,
		"visible words":     other.ID,
		"markup":            0, // the plain text version is enough
		"hidden":            0, // a style sheet
		`" OR visible`:      0, // not taken for syntax
	} {
		found, err := a.Search(t.Context(), query, 10)
		must(t, err)
		if (want == 0 && len(found) != 0) || (want != 0 && (len(found) != 1 || found[0].ID != want)) {
			t.Errorf("Search(%q) = %v, want message %d", query, found, want)
		}
	}
}

func TestBlobIsExact(t *testing.T) {
	a := account(t, newStore(t))
	raw := "Subject: x\r\n\r\n\xff\x00 any bytes\r\n"
	for range 2 {
		must(t, a.Deliver(t.Context(), Junk, strings.NewReader(raw), time.Now()))
	}
	list, err := a.Messages(t.Context(), Junk)
	must(t, err)
	if len(list) != 2 || list[0].Blob != list[1].Blob {
		t.Fatalf("got %v, want two messages with one blob", list)
	}
	f, err := a.OpenBlob(list[0].Blob)
	must(t, err)
	defer func() { _ = f.Close() }()
	got, err := io.ReadAll(f)
	must(t, err)
	if string(got) != raw {
		t.Errorf("got %q, want %q", got, raw)
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("broken") }

func TestFailedDeliveryLeavesNothing(t *testing.T) {
	a := account(t, newStore(t))
	raw := io.MultiReader(strings.NewReader("Subject: x\r\n"), brokenReader{})
	if err := a.Deliver(t.Context(), Inbox, raw, time.Now()); err == nil {
		t.Fatal("no error")
	}
	files, err := os.ReadDir(filepath.Join(a.dir, "blobs"))
	must(t, err)
	if len(files) != 0 {
		t.Errorf("left behind: %v", files)
	}
}

func TestConcurrentDelivery(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	must(t, s.AddDomain(ctx, "example.org"))
	must(t, s.AddAccount(ctx, "ann@example.org"))
	const n = 50
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			a, release, err := s.Account(ctx, 1)
			if err != nil {
				t.Error(err)
				return
			}
			defer release()
			if err := a.Deliver(ctx, Inbox, strings.NewReader(fmt.Sprintf("Subject: %d\r\n\r\n", i)), time.Now()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	a, release, err := s.Account(ctx, 1)
	must(t, err)
	defer release()
	list, err := a.Messages(ctx, Inbox)
	must(t, err)
	if len(list) != n || list[n-1].UID != n {
		t.Errorf("got %d messages, want %d with consecutive UIDs", len(list), n)
	}
}

func TestIdleAccountCloses(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	must(t, s.AddDomain(ctx, "example.org"))
	must(t, s.AddAccount(ctx, "ann@example.org"))
	_, release, err := s.Account(ctx, 1)
	must(t, err)
	e := s.open[1]
	s.closeIdle(1, e)
	if s.open[1] != e {
		t.Fatal("closed while in use")
	}
	release()
	s.closeIdle(1, e)
	if len(s.open) != 0 {
		t.Fatal("still open")
	}
	_, release, err = s.Account(ctx, 1)
	must(t, err)
	release()
}

// A lost volume must not look like an empty mailbox.
func TestMissingDatabaseIsAnError(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	must(t, s.AddDomain(ctx, "example.org"))
	must(t, s.AddAccount(ctx, "ann@example.org"))
	must(t, os.Remove(filepath.Join(s.accountDir(1), "mail.db")))
	if _, _, err := s.Account(context.Background(), 1); err == nil {
		t.Fatal("no error")
	}
	if len(s.open) != 0 {
		t.Error("the failure is remembered")
	}
}

// Mail programs keep messages by uidvalidity and UID. A new mailbox with the
// uidvalidity of a deleted one would show them the wrong messages.
func TestRecreatedMailboxHasNewUIDValidity(t *testing.T) {
	a := account(t, newStore(t))
	last := uint32(0)
	for range 3 {
		must(t, a.CreateMailbox(t.Context(), "Work"))
		m, err := a.Mailbox(t.Context(), "Work")
		must(t, err)
		if m.UIDValidity <= last {
			t.Errorf("uidvalidity %d after %d", m.UIDValidity, last)
		}
		last = m.UIDValidity
		must(t, a.DeleteMailbox(t.Context(), "Work"))
	}
}

func TestDeleteMailboxTree(t *testing.T) {
	a, ctx := account(t, newStore(t)), t.Context()
	paths := func() string {
		list, err := a.Mailboxes(ctx)
		must(t, err)
		var own []string
		for _, m := range list {
			if m.Role == "" || strings.Contains(m.Path, "/") {
				own = append(own, m.Path)
			}
		}
		return strings.Join(own, " ")
	}
	blobs := func() int {
		n := 0
		must(t, filepath.WalkDir(filepath.Join(a.dir, "blobs"), func(_ string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				n++
			}
			return err
		}))
		return n
	}
	for i, path := range []string{"Work", "Work/Bills", "Work/Bills/2026", "Workshop"} {
		must(t, a.CreateMailbox(ctx, path))
		deliver(t, a, "Subject: "+path, "", strconv.Itoa(i))
		inbox, err := a.Mailbox(ctx, "INBOX")
		must(t, err)
		m, err := a.Mailbox(ctx, path)
		must(t, err)
		_, err = a.db.ExecContext(ctx, `UPDATE message SET mailbox = ? WHERE mailbox = ?`, m.ID, inbox.ID)
		must(t, err)
	}

	must(t, a.RenameMailbox(ctx, "Archive", "Work/Archive"))
	if err := a.DeleteMailboxTree(ctx, "Work"); !errors.Is(err, ErrProtected) {
		t.Errorf("with a role inside: %v", err)
	}
	if got := paths(); got != "Work Work/Archive Work/Bills Work/Bills/2026 Workshop" || blobs() != 4 {
		t.Errorf("after the refusal: %s, %d files", got, blobs())
	}

	must(t, a.RenameMailbox(ctx, "Work/Archive", "Archive"))
	must(t, a.DeleteMailboxTree(ctx, "Work"))
	if got := paths(); got != "Workshop" || blobs() != 1 {
		t.Errorf("left: %s, %d files", got, blobs())
	}
	if err := a.DeleteMailboxTree(ctx, "Work"); !errors.Is(err, ErrNoMailbox) {
		t.Errorf("again: %v", err)
	}
}

func TestLogin(t *testing.T) {
	s := newStore(t)
	account(t, s)
	accounts, err := s.Accounts(t.Context())
	must(t, err)
	addr := accounts[0]
	password, err := s.AddPassword(t.Context(), addr, "phone")
	must(t, err)
	if _, err := s.AddPassword(t.Context(), addr, "phone"); !errors.Is(err, ErrExists) {
		t.Errorf("second password of one name: %v", err)
	}
	for _, p := range []string{password, strings.ToUpper(strings.ReplaceAll(password, "-", " "))} {
		if _, err := s.Login(t.Context(), addr, p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"", "-", password + "a"} {
		if _, err := s.Login(t.Context(), addr, p); !errors.Is(err, ErrLogin) {
			t.Errorf("%q: %v", p, err)
		}
	}
	must(t, s.RemovePassword(t.Context(), addr, "phone"))
	if _, err := s.Login(t.Context(), addr, password); !errors.Is(err, ErrLogin) {
		t.Errorf("removed password: %v", err)
	}
}
