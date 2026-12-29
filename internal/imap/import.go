package imap

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"

	"github.com/infoma-tech/holub/internal/store"
)

const (
	listBatch = 500 // messages to look at with one command
	loadBatch = 50  // messages to load with one command
)

// source is a mailbox on the other server.
type source struct {
	name string
	path string // here
	last bool   // has copies of what is in the other mailboxes
}

// Import copies all mail of an account on another server, over a connection that
// is logged in. It changes nothing there. What the account already has is left
// out, so it can run again for the mail that came later.
func Import(ctx context.Context, c *imapclient.Client, a *store.Account, report func(string)) error {
	// The library gets the names of mailboxes wrong with servers that know
	// IMAP4rev2. Without it, it uses the older encoding, which they all take.
	// Asking once more makes sure that no answer is on its way to undo this.
	if _, err := c.Capability().Wait(); err != nil {
		return fmt.Errorf("capabilities: %w", err)
	}
	delete(c.Caps(), imap.CapIMAP4rev2)
	list, err := c.List("", "*", nil).Collect()
	if err != nil {
		return fmt.Errorf("list mailboxes: %w", err)
	}
	mailboxes, err := a.Mailboxes(ctx)
	if err != nil {
		return err
	}
	paths := map[store.Role]string{}
	for _, m := range mailboxes {
		paths[m.Role] = m.Path
	}
	for _, s := range sources(list, paths) {
		if err := ctx.Err(); err != nil {
			return err
		}
		added, known, err := importMailbox(ctx, c, a, s)
		if err != nil {
			return fmt.Errorf("%s: %w", s.name, err)
		}
		report(fmt.Sprintf("%s -> %s: %d new, %d already here", s.name, s.path, added, known))
	}
	return nil
}

// roles are the names of special mailboxes on servers that do not tell their
// purpose.
var roles = map[string]store.Role{
	"drafts": store.Drafts, "draft": store.Drafts,
	"sent": store.Sent, "sent items": store.Sent, "sent messages": store.Sent, "sent mail": store.Sent,
	"trash": store.Trash, "deleted items": store.Trash, "deleted messages": store.Trash, "bin": store.Trash,
	"junk": store.Junk, "spam": store.Junk, "junk mail": store.Junk, "junk e-mail": store.Junk, "bulk mail": store.Junk,
	"archive": store.Archive, "archives": store.Archive,
}

// sources decides what to copy, and where to.
func sources(list []*imap.ListData, paths map[store.Role]string) []source {
	// Some servers keep all mailboxes inside INBOX.
	nested := true
	for _, m := range list {
		if !strings.EqualFold(m.Mailbox, "INBOX") && (m.Delim == 0 || !strings.HasPrefix(strings.ToUpper(m.Mailbox), "INBOX"+string(m.Delim))) {
			nested = false
		}
	}
	var out []source
	for _, m := range list {
		has := func(attributes ...imap.MailboxAttr) bool {
			return slices.ContainsFunc(m.Attrs, func(a imap.MailboxAttr) bool {
				return slices.ContainsFunc(attributes, func(b imap.MailboxAttr) bool { return strings.EqualFold(string(a), string(b)) })
			})
		}
		// The last two are views of messages that are elsewhere.
		if has(imap.MailboxAttrNoSelect, imap.MailboxAttrNonExistent, imap.MailboxAttrFlagged, imap.MailboxAttrImportant) {
			continue
		}
		names := []string{m.Mailbox}
		if m.Delim != 0 {
			names = strings.Split(m.Mailbox, string(m.Delim))
		}
		if nested && len(names) > 1 {
			names = names[1:]
		}
		s := source{name: m.Mailbox, last: has(imap.MailboxAttrAll)}
		role := store.Role("")
		switch {
		case strings.EqualFold(m.Mailbox, "INBOX"):
			role = store.Inbox
		case has(imap.MailboxAttrDrafts):
			role = store.Drafts
		case has(imap.MailboxAttrSent):
			role = store.Sent
		case has(imap.MailboxAttrTrash):
			role = store.Trash
		case has(imap.MailboxAttrJunk):
			role = store.Junk
		case has(imap.MailboxAttrArchive, imap.MailboxAttrAll):
			role = store.Archive
		case len(names) == 1:
			role = roles[strings.ToLower(names[0])]
		}
		if s.path = paths[role]; role == "" {
			for i, name := range names {
				names[i] = strings.TrimSpace(strings.ReplaceAll(name, "/", "-"))
			}
			s.path = strings.Join(slices.DeleteFunc(names, func(n string) bool { return n == "" }), "/")
		}
		out = append(out, s)
	}
	// A message goes to the first mailbox that has it.
	order := func(s source) int {
		switch {
		case strings.EqualFold(s.name, "INBOX"):
			return 0
		case s.last:
			return 2
		}
		return 1
	}
	slices.SortStableFunc(out, func(a, b source) int { return order(a) - order(b) })
	return out
}

type remoteMessage struct {
	flags []string
	*imapclient.FetchMessageBuffer
}

func importMailbox(ctx context.Context, c *imapclient.Client, a *store.Account, s source) (added, known int, err error) {
	selected, err := c.Select(s.name, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return 0, 0, err
	}
	header := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, HeaderFields: []string{"Message-ID"}, Peek: true}
	total := selected.NumMessages
	wanted := map[imap.UID]remoteMessage{}
	for from := uint32(1); from <= total; from += listBatch {
		var set imap.SeqSet
		set.AddRange(from, min(total, from+listBatch-1))
		list, err := c.Fetch(set, &imap.FetchOptions{UID: true, Flags: true, InternalDate: true, RFC822Size: true, BodySection: []*imap.FetchItemBodySection{header}}).Collect()
		if err != nil {
			return added, known, err
		}
		for _, m := range list {
			r := remoteMessage{FetchMessageBuffer: m}
			for _, f := range m.Flags {
				r.flags = append(r.flags, string(f))
			}
			if slices.ContainsFunc(r.flags, func(f string) bool { return strings.EqualFold(f, `\Deleted`) }) {
				continue
			}
			have, err := a.Has(ctx, messageID(m.FindBodySection(header)), m.RFC822Size)
			if err != nil {
				return added, known, err
			}
			if have {
				known++
			} else {
				wanted[m.UID] = r
			}
		}
	}
	uids := make([]imap.UID, 0, len(wanted))
	for uid := range wanted {
		uids = append(uids, uid)
	}
	slices.Sort(uids)
	for batch := range slices.Chunk(uids, loadBatch) {
		cmd := c.Fetch(imap.UIDSetNum(batch...), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{{Peek: true}}})
		for m := cmd.Next(); m != nil; m = cmd.Next() {
			ok, err := importMessage(ctx, a, s.path, m, wanted)
			if err != nil {
				// What the server still sends has to go before the next command, and
				// there is none.
				return added, known, err
			}
			if ok {
				added++
			} else {
				known++
			}
		}
		if err := cmd.Close(); err != nil {
			return added, known, err
		}
		if err := ctx.Err(); err != nil {
			return added, known, err
		}
	}
	return added, known, nil
}

func messageID(header []byte) string {
	h, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(header)))
	if err != nil {
		return ""
	}
	var m mail.Header
	m.Header.Header = h
	id, _ := m.MessageID()
	return id
}

func importMessage(ctx context.Context, a *store.Account, path string, m *imapclient.FetchMessageData, wanted map[imap.UID]remoteMessage) (added bool, err error) {
	var uid imap.UID
	for item := m.Next(); item != nil; item = m.Next() {
		switch item := item.(type) {
		case imapclient.FetchItemDataUID:
			uid = item.UID
		case imapclient.FetchItemDataBodySection:
			if item.Literal == nil {
				return false, errors.New("the server sent no content for a message")
			}
			r, ok := wanted[uid]
			if !ok { // the UID comes after the content
				b, err := io.ReadAll(item.Literal)
				if err != nil {
					return false, err
				}
				defer func() {
					if r, ok := wanted[uid]; ok && err == nil {
						added, err = a.Import(ctx, path, bytes.NewReader(b), r.flags, r.InternalDate)
					}
				}()
				continue
			}
			if added, err = a.Import(ctx, path, item.Literal, r.flags, r.InternalDate); err != nil {
				return false, err
			}
		}
	}
	return added, nil
}
