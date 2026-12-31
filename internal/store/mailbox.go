package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

var (
	ErrNoMailbox   = errors.New("no such mailbox")
	ErrHasChildren = errors.New("the mailbox contains others")
	ErrProtected   = errors.New("this mailbox cannot be changed that way")
	ErrBadName     = errors.New("bad mailbox name")
)

type Mailbox struct {
	ID          int64
	Path        string // names from the top, joined by "/"
	Role        Role   // empty for most
	Subscribed  bool
	UIDValidity uint32
	UIDNext     uint32

	name   string
	parent int64
}

// Status counts the messages of a mailbox.
type Status struct {
	Messages, Unseen, Deleted uint32
	Size                      int64
	Newest                    int64 // id of the message that was added last
}

// Mailboxes returns all mailboxes, sorted by path.
func (a *Account) Mailboxes(ctx context.Context) ([]Mailbox, error) {
	return mailboxes(ctx, a.db)
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func mailboxes(ctx context.Context, db querier) ([]Mailbox, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, coalesce(parent, 0), name, coalesce(role, ''), subscribed, uidvalidity, uidnext FROM mailbox`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []Mailbox
	byID := map[int64]Mailbox{}
	for rows.Next() {
		var m Mailbox
		if err := rows.Scan(&m.ID, &m.parent, &m.name, &m.Role, &m.Subscribed, &m.UIDValidity, &m.UIDNext); err != nil {
			return nil, err
		}
		list = append(list, m)
		byID[m.ID] = m
	}
	for i := range list {
		m := &list[i]
		m.Path = m.name
		for p := m.parent; p != 0; p = byID[p].parent {
			m.Path = byID[p].name + "/" + m.Path
		}
	}
	slices.SortFunc(list, func(a, b Mailbox) int { return strings.Compare(a.Path, b.Path) })
	return list, rows.Err()
}

// Mailbox finds a mailbox by path, or returns ErrNoMailbox.
func (a *Account) Mailbox(ctx context.Context, path string) (Mailbox, error) {
	return findMailbox(ctx, a.db, path)
}

func findMailbox(ctx context.Context, db querier, path string) (Mailbox, error) {
	list, err := mailboxes(ctx, db)
	if err != nil {
		return Mailbox{}, err
	}
	path = canonicalPath(path)
	i := slices.IndexFunc(list, func(m Mailbox) bool { return m.Path == path })
	if i < 0 {
		return Mailbox{}, fmt.Errorf("%q: %w", path, ErrNoMailbox)
	}
	return list[i], nil
}

// canonicalPath writes INBOX, whose name has no case in IMAP, in upper case.
func canonicalPath(path string) string {
	first, rest, nested := strings.Cut(path, "/")
	if !strings.EqualFold(first, "INBOX") {
		return path
	}
	if !nested {
		return "INBOX"
	}
	return "INBOX/" + rest
}

func (a *Account) MailboxStatus(ctx context.Context, mailbox int64) (Status, error) {
	var s Status
	err := a.db.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(instr(flags, '"\\Seen"') = 0), 0),
		coalesce(sum(instr(flags, '"\\Deleted"') > 0), 0), coalesce(sum(size), 0), coalesce(max(id), 0)
		FROM message WHERE mailbox = ?`, mailbox).Scan(&s.Messages, &s.Unseen, &s.Deleted, &s.Size, &s.Newest)
	return s, err
}

// CreateMailbox creates a mailbox and the ones above it that are missing.
func (a *Account) CreateMailbox(ctx context.Context, path string) error {
	return a.update(ctx, func(tx *sql.Tx) error {
		if _, err := findMailbox(ctx, tx, path); err == nil {
			return fmt.Errorf("%q: %w", path, ErrExists)
		} else if !errors.Is(err, ErrNoMailbox) {
			return err
		}
		_, err := makePath(ctx, tx, path)
		return err
	})
}

// makePath returns the id of the mailbox at path, and creates what is missing.
func makePath(ctx context.Context, tx *sql.Tx, path string) (int64, error) {
	var parent int64
	for name := range strings.SplitSeq(canonicalPath(path), "/") {
		if err := checkName(name); err != nil {
			return 0, err
		}
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM mailbox WHERE coalesce(parent, 0) = ? AND name = ?`, parent, name).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			// With the number of mailboxes ever made, the uidvalidity is always
			// higher than that of an earlier mailbox of this name, even if that one
			// was deleted within the same second.
			err = tx.QueryRowContext(ctx, `INSERT INTO mailbox (parent, name, uidvalidity)
				VALUES (nullif(?, 0), ?, unixepoch() + (SELECT seq FROM sqlite_sequence WHERE name = 'mailbox')) RETURNING id`, parent, name).Scan(&id)
			if err == nil {
				_, err = logChange(ctx, tx, "mailbox", id, "create")
			}
		}
		if err != nil {
			return 0, err
		}
		parent = id
	}
	return parent, nil
}

func checkName(name string) error {
	if name == "" || len(name) > 200 || strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f || r == '\uFFFD' }) {
		return fmt.Errorf("%q: %w", name, ErrBadName)
	}
	return nil
}

// DeleteMailbox removes a mailbox with its messages. Mailboxes with a role
// stay, because the server itself puts mail there.
func (a *Account) DeleteMailbox(ctx context.Context, path string) error {
	var blobs []string
	err := a.update(ctx, func(tx *sql.Tx) error {
		m, err := findMailbox(ctx, tx, path)
		if err != nil {
			return err
		}
		if m.Role != "" {
			return fmt.Errorf("%q: %w", path, ErrProtected)
		}
		var children int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM mailbox WHERE parent = ?`, m.ID).Scan(&children); err != nil {
			return err
		}
		if children > 0 {
			return fmt.Errorf("%q: %w", path, ErrHasChildren)
		}
		blobs, err = destroyMailbox(ctx, tx, m)
		return err
	})
	if err != nil {
		return err
	}
	return a.dropBlobs(ctx, blobs)
}

// DeleteMailboxTree removes a mailbox and all those inside it, with their
// messages. If one of them has a role, everything stays.
func (a *Account) DeleteMailboxTree(ctx context.Context, path string) error {
	var blobs []string
	err := a.update(ctx, func(tx *sql.Tx) error {
		top, err := findMailbox(ctx, tx, path)
		if err != nil {
			return err
		}
		list, err := mailboxes(ctx, tx)
		if err != nil {
			return err
		}
		for _, m := range slices.Backward(list) { // sorted by path, so the inner ones go first
			if m.ID != top.ID && !strings.HasPrefix(m.Path, top.Path+"/") {
				continue
			}
			if m.Role != "" {
				return fmt.Errorf("%q: %w", m.Path, ErrProtected)
			}
			gone, err := destroyMailbox(ctx, tx, m)
			if err != nil {
				return err
			}
			blobs = append(blobs, gone...)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return a.dropBlobs(ctx, blobs)
}

func destroyMailbox(ctx context.Context, tx *sql.Tx, m Mailbox) (blobs []string, err error) {
	if blobs, err = destroy(ctx, tx, `mailbox = ?`, m.ID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mailbox WHERE id = ?`, m.ID); err != nil {
		return nil, err
	}
	_, err = logChange(ctx, tx, "mailbox", m.ID, "destroy")
	return blobs, err
}

// RenameMailbox moves a mailbox, and the ones in it, to another path. INBOX
// stays, and its messages move instead, as RFC 9051 wants.
func (a *Account) RenameMailbox(ctx context.Context, from, to string) error {
	return a.update(ctx, func(tx *sql.Tx) error {
		m, err := findMailbox(ctx, tx, from)
		if err != nil {
			return err
		}
		to := canonicalPath(to)
		if _, err := findMailbox(ctx, tx, to); err == nil {
			return fmt.Errorf("%q: %w", to, ErrExists)
		} else if !errors.Is(err, ErrNoMailbox) {
			return err
		}
		if m.Role == Inbox {
			dest, err := makePath(ctx, tx, to)
			if err != nil {
				return err
			}
			ids, err := queryIDs(ctx, tx, `SELECT id FROM message WHERE mailbox = ? ORDER BY uid`, m.ID)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if _, err := moveMessage(ctx, tx, id, dest); err != nil {
					return err
				}
			}
			return nil
		}
		if strings.HasPrefix(to, m.Path+"/") {
			return fmt.Errorf("%q: %w: it would contain itself", to, ErrBadName)
		}
		var parent int64
		name := to
		if i := strings.LastIndexByte(to, '/'); i >= 0 {
			name = to[i+1:]
			if parent, err = makePath(ctx, tx, to[:i]); err != nil {
				return err
			}
		}
		if err := checkName(name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mailbox SET parent = nullif(?, 0), name = ? WHERE id = ?`, parent, name, m.ID); err != nil {
			return err
		}
		_, err = logChange(ctx, tx, "mailbox", m.ID, "update")
		return err
	})
}

func (a *Account) Subscribe(ctx context.Context, path string, subscribed bool) error {
	return a.update(ctx, func(tx *sql.Tx) error {
		m, err := findMailbox(ctx, tx, path)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mailbox SET subscribed = ? WHERE id = ?`, subscribed, m.ID); err != nil {
			return err
		}
		_, err = logChange(ctx, tx, "mailbox", m.ID, "update")
		return err
	})
}

func queryIDs(ctx context.Context, db querier, query string, args ...any) ([]int64, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
