package imap

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/infoma-tech/holub/internal/store"
)

func TestImport(t *testing.T) {
	from, to := setup(t), setup(t)
	from.deliver(t, "one", "first")
	from.deliver(t, "two", "second")
	ctx := t.Context()
	c := from.login(t, nil)
	check(t, c.Create("Work/Bills", nil).Wait())
	check(t, from.account.CreateMailbox(ctx, "Робота & R&D"))
	selectBox(t, c, "INBOX")
	_, err := c.Copy(imap.UIDSetNum(1), "Work/Bills").Wait()
	check(t, err)
	date := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, m := range []struct{ path, raw, flag string }{
		{"Sent", "Subject: no id\r\n\r\nmine", `\Answered`}, {"Work/Bills", "Message-ID: <3@x>\r\nSubject: bill\r\n\r\npay", "$label"}, {"Робота & R&D", "Subject: names\r\n\r\nx", `\Seen`}, {"Trash", "Message-ID: <4@x>\r\n\r\ngone", `\Deleted`}} {
		_, _, err := from.account.Append(ctx, m.path, strings.NewReader(m.raw), []string{m.flag}, date)
		check(t, err)
	}
	run := func() []string {
		t.Helper()
		var lines []string
		check(t, Import(ctx, c, to.account, func(s string) { lines = append(lines, s) }))
		return lines
	}
	lines := run()
	if !slices.Contains(lines, "Work/Bills -> Work/Bills: 1 new, 1 already here") || !slices.Contains(lines, "Sent -> Sent: 1 new, 0 already here") || !slices.Contains(lines, "Робота & R&D -> Робота & R&D: 1 new, 0 already here") {
		t.Errorf("first import: %q", lines)
	}
	bills, err := to.account.Mailbox(ctx, "Work/Bills")
	check(t, err)
	list, _, err := to.account.Entries(ctx, bills.ID)
	check(t, err)
	if len(list) != 1 || !slices.Equal(list[0].Flags, []string{"$label"}) {
		t.Fatalf("imported: %+v", list)
	}
	if m, err := to.account.MessagesByID(ctx, []int64{list[0].ID}); err != nil || !m[0].ReceivedAt.Equal(date) {
		t.Errorf("date: %+v, %v", m, err)
	}
	if n, err := to.account.Messages(ctx, store.Inbox); err != nil || len(n) != 2 || n[0].Seen() {
		t.Errorf("inbox: %+v, %v", n, err)
	}

	from.deliver(t, "three", "third")
	for _, line := range run() {
		if want := "0 new"; strings.HasPrefix(line, "INBOX") {
			if !strings.Contains(line, "1 new, 2 already here") {
				t.Errorf("second import: %s", line)
			}
		} else if !strings.Contains(line, want) {
			t.Errorf("second import: %s", line)
		}
	}
}

func TestImportSources(t *testing.T) {
	paths := map[store.Role]string{store.Inbox: "INBOX", store.Sent: "Sent", store.Trash: "Trash", store.Archive: "Archive", store.Junk: "Junk", store.Drafts: "Drafts"}
	names := func(list ...*imap.ListData) (out []string) {
		for _, s := range sources(list, paths) {
			out = append(out, s.name+"="+s.path)
		}
		return out
	}
	box := func(delim rune, name string, attrs ...imap.MailboxAttr) *imap.ListData {
		return &imap.ListData{Delim: delim, Mailbox: name, Attrs: attrs}
	}
	for name, tt := range map[string]struct{ got, want []string }{
		"like Gmail": {names(box('/', "[Gmail]", `\Noselect`), box('/', "[Gmail]/All Mail", `\All`), box('/', "[Gmail]/Надіслані", `\Sent`), box('/', "[Gmail]/Starred", `\Flagged`),
			box('/', "Work/A"), box('/', "INBOX")),
			[]string{"INBOX=INBOX", "[Gmail]/Надіслані=Sent", "Work/A=Work/A", "[Gmail]/All Mail=Archive"}},
		"all in INBOX": {names(box('.', "INBOX"), box('.', "INBOX.Sent"), box('.', "INBOX.a/b.c")),
			[]string{"INBOX=INBOX", "INBOX.Sent=Sent", "INBOX.a/b.c=a-b/c"}},
		"flat": {names(box(0, "INBOX"), box(0, "Deleted Items"), box(0, "Other")),
			[]string{"INBOX=INBOX", "Deleted Items=Trash", "Other=Other"}},
	} {
		if !slices.Equal(tt.got, tt.want) {
			t.Errorf("%s: got %q, want %q", name, tt.got, tt.want)
		}
	}
}
