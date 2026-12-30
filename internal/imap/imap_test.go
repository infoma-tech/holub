package imap

import (
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/infoma-tech/holub/internal/journal"
	"github.com/infoma-tech/holub/internal/store"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	addr, password string
	account        *store.Account
}

func setup(t *testing.T) fixture {
	t.Helper()
	ctx := t.Context()
	st, err := store.Open(ctx, t.TempDir())
	check(t, err)
	t.Cleanup(func() { _ = st.Close() })
	check(t, st.AddDomain(ctx, "example.org"))
	check(t, st.AddAccount(ctx, "ann@example.org"))
	password, err := st.AddPassword(ctx, "ann@example.org", "test")
	check(t, err)
	account, release, err := st.Account(ctx, 1)
	check(t, err)
	t.Cleanup(release)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	server := (&Server{Store: st, Log: slog.New(slog.DiscardHandler), InsecureAuth: true}).New()
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })
	return fixture{ln.Addr().String(), password, account}
}

func (f fixture) deliver(t *testing.T, subject, body string) {
	t.Helper()
	raw := "From: Bob <bob@example.net>\r\nTo: ann@example.org\r\nDate: Mon, 28 Dec 2026 23:30:00 -0500\r\nSubject: " + subject + "\r\n\r\n" + body + "\r\n"
	check(t, f.account.Deliver(t.Context(), store.Inbox, strings.NewReader(raw), time.Now()))
}

func (f fixture) login(t *testing.T, options *imapclient.Options) *imapclient.Client {
	t.Helper()
	c, err := imapclient.DialInsecure(f.addr, options)
	check(t, err)
	t.Cleanup(func() { _ = c.Close() })
	check(t, c.Login("Ann@example.org", f.password).Wait())
	return c
}

func selectBox(t *testing.T, c *imapclient.Client, name string) *imap.SelectData {
	t.Helper()
	data, err := c.Select(name, nil).Wait()
	check(t, err)
	return data
}

func TestLoginNeedsThePassword(t *testing.T) {
	f := setup(t)
	c, err := imapclient.DialInsecure(f.addr, nil)
	check(t, err)
	defer func() { _ = c.Close() }()
	if err := c.Login("ann@example.org", "wrong").Wait(); err == nil {
		t.Fatal("a wrong password was accepted")
	}
	check(t, c.Login("ann@example.org", f.password).Wait())
}

func TestReadAndSearch(t *testing.T) {
	f := setup(t)
	f.deliver(t, "=?utf-8?b?0J/RgNC40LLRltGC?=", "Coffee at noon") // Привіт
	f.deliver(t, "Report", "Numbers for December")
	c := f.login(t, nil)
	if data := selectBox(t, c, "inbox"); data.NumMessages != 2 || data.UIDNext != 3 {
		t.Errorf("select: %+v", data)
	}

	whole := &imap.FetchItemBodySection{}
	messages, err := c.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{Envelope: true, Flags: true, BodySection: []*imap.FetchItemBodySection{whole}}).Collect()
	check(t, err)
	m := messages[0]
	if m.Envelope.Subject != "Привіт" || !slices.Contains(m.Flags, imap.FlagSeen) || !strings.HasSuffix(string(m.FindBodySection(whole)), "\r\n\r\nCoffee at noon\r\n") {
		t.Errorf("fetch: %+v %+v", m, m.Envelope)
	}

	date := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	for name, tt := range map[string]struct {
		criteria imap.SearchCriteria
		want     []imap.UID
	}{
		"word":          {imap.SearchCriteria{Body: []string{"coff"}}, []imap.UID{1}},
		"syntax":        {imap.SearchCriteria{Text: []string{`"noon" OR`}}, nil},
		"subject":       {imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Subject", Value: "привіт"}}}, []imap.UID{1}},
		"other header":  {imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "To", Value: "ANN@"}}}, []imap.UID{1, 2}},
		"unseen":        {imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagSeen}}, []imap.UID{2}},
		"not":           {imap.SearchCriteria{Not: []imap.SearchCriteria{{Text: []string{"report"}}}}, []imap.UID{1}},
		"or":            {imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{{Text: []string{"report"}}, {Text: []string{"coffee"}}}}}, []imap.UID{1, 2}},
		"sender's day":  {imap.SearchCriteria{SentSince: date(28), SentBefore: date(29)}, []imap.UID{1, 2}},
		"another's day": {imap.SearchCriteria{SentSince: date(29)}, nil},
	} {
		data, err := c.UIDSearch(&tt.criteria, nil).Wait()
		check(t, err)
		if got := data.AllUIDs(); !slices.Equal(got, tt.want) {
			t.Errorf("%s: got %v, want %v", name, got, tt.want)
		}
	}
}

// One client must hear what another does, in an order that keeps its sequence
// numbers right.
func TestTwoClients(t *testing.T) {
	f := setup(t)
	for _, s := range []string{"one", "two", "three"} {
		f.deliver(t, s, s)
	}
	events := make(chan string, 20)
	idler := f.login(t, &imapclient.Options{UnilateralDataHandler: &imapclient.UnilateralDataHandler{
		Expunge: func(seq uint32) { events <- "expunge " + string('0'+rune(seq)) },
		Mailbox: func(d *imapclient.UnilateralDataMailbox) {
			if d.NumMessages != nil {
				events <- "exists " + string('0'+rune(*d.NumMessages))
			}
		},
		Fetch: func(m *imapclient.FetchMessageData) {
			if b, err := m.Collect(); err == nil {
				events <- "flags " + string('0'+rune(b.SeqNum))
			}
		},
	}})
	selectBox(t, idler, "INBOX")
	idle, err := idler.Idle()
	check(t, err)
	next := func(want string) {
		t.Helper()
		select {
		case got := <-events:
			if got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %q", want)
		}
	}

	other := f.login(t, nil)
	selectBox(t, other, "INBOX")
	add := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagFlagged}}
	check(t, other.Store(imap.SeqSetNum(3), add, nil).Close())
	next("flags 3")
	f.deliver(t, "four", "four")
	next("exists 4")
	moved, err := other.Move(imap.UIDSetNum(1, 2), "Archive").Wait()
	check(t, err)
	if moved.SourceUIDs.String() != "1:2" || moved.DestUIDs.String() != "1:2" {
		t.Errorf("move: %+v", moved)
	}
	next("expunge 1")
	next("expunge 1")
	check(t, idle.Close())

	// The idler's first message is now "three", which has UID 3.
	list, err := idler.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{UID: true}).Collect()
	check(t, err)
	if len(list) != 1 || list[0].UID != 3 {
		t.Errorf("after the move: %+v", list)
	}
}

func TestMailboxes(t *testing.T) {
	f := setup(t)
	f.deliver(t, "one", "one")
	c := f.login(t, nil)
	check(t, c.Create("Work/Reports", nil).Wait())
	check(t, c.Rename("Work", "Робота", nil).Wait())
	check(t, c.Rename("INBOX", "Old", nil).Wait())
	list, err := c.List("", "*", &imap.ListOptions{ReturnStatus: &imap.StatusOptions{NumMessages: true}}).Collect()
	check(t, err)
	got := map[string]uint32{}
	for _, m := range list {
		got[m.Mailbox] = *m.Status.NumMessages
	}
	if n, ok := got["Робота/Reports"]; !ok || n != 0 || got["Old"] != 1 || got["INBOX"] != 0 {
		t.Errorf("got %v", got)
	}
	for _, name := range []string{"Робота", "Sent", "INBOX"} { // one has a child, the others a role
		if c.Delete(name).Wait() == nil {
			t.Errorf("%s was deleted", name)
		}
	}
	check(t, c.Delete("Old").Wait())

	// The search index and the file of a destroyed message go too.
	if found, err := f.account.Search(t.Context(), "one", 10); err != nil || len(found) != 0 {
		t.Errorf("found %v, %v", found, err)
	}
}

func TestReadOnly(t *testing.T) {
	f := setup(t)
	f.deliver(t, "one", "one")
	c := f.login(t, nil)
	_, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait()
	check(t, err)
	body := &imap.FetchOptions{Flags: true, BodySection: []*imap.FetchItemBodySection{{}}}
	list, err := c.Fetch(imap.SeqSetNum(1), body).Collect()
	check(t, err)
	if len(list[0].Flags) != 0 {
		t.Errorf("reading set %v", list[0].Flags)
	}
	if c.Store(imap.SeqSetNum(1), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close() == nil {
		t.Error("STORE worked")
	}
}

// A mail program set to STARTTLS talks without TLS. The log must say who it is.
func TestPlainClientOnTLSPort(t *testing.T) {
	web := httptest.NewUnstartedServer(nil)
	web.StartTLS()
	t.Cleanup(web.Close)
	recent := journal.New()
	server := (&Server{Log: slog.New(recent.Handler(slog.NewTextHandler(t.Output(), nil)))}).New()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	go func() { _ = server.Serve(tls.NewListener(ln, &tls.Config{Certificates: web.TLS.Certificates})) }()
	t.Cleanup(func() { _ = server.Close() })

	conn, err := net.Dial("tcp", ln.Addr().String())
	check(t, err)
	defer func() { _ = conn.Close() }()
	_, err = io.WriteString(conn, "a1 CAPABILITY\r\n")
	check(t, err)
	_, _ = io.ReadAll(conn)
	lines, _ := recent.Lines()
	if len(lines) == 0 || !slices.ContainsFunc(lines, func(l journal.Line) bool {
		return l.Message == "imap tls handshake failed" && strings.HasPrefix(l.Details, "remote=127.0.0.1 ")
	}) {
		t.Errorf("log: %+v", lines)
	}
}
