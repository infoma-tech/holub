package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
)

var (
	ErrNoFilter    = errors.New("no such filter")
	ErrEmptyFilter = errors.New("the filter has no condition or no action")
)

// MailFilter handles new mail in the inbox. The texts are conditions: those that are
// not empty all have to occur in the message, in upper or lower case.
type MailFilter struct {
	ID         int64
	Sender     string
	Recipients string
	Subject    string
	Body       string

	Mailbox int64 // where to put the message; 0: it stays in the inbox
	Seen    bool
	Flagged bool
}

func (f MailFilter) flags() []string {
	var out []string
	if f.Seen {
		out = append(out, `\Seen`)
	}
	if f.Flagged {
		out = append(out, `\Flagged`)
	}
	return out
}

func (f MailFilter) matches(m info) bool {
	for _, c := range [][2]string{{m.sender, f.Sender}, {m.recipients, f.Recipients}, {m.subject, f.Subject}, {m.text, f.Body}} {
		if c[1] != "" && !strings.Contains(strings.ToLower(c[0]), strings.ToLower(c[1])) {
			return false
		}
	}
	return true
}

// Filters returns the filters in the order in which they apply.
func (a *Account) Filters(ctx context.Context) ([]MailFilter, error) { return filters(ctx, a.db) }

func filters(ctx context.Context, db querier) ([]MailFilter, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, sender, recipients, subject, body, coalesce(mailbox, 0), seen, flagged FROM filter ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []MailFilter
	for rows.Next() {
		var f MailFilter
		if err := rows.Scan(&f.ID, &f.Sender, &f.Recipients, &f.Subject, &f.Body, &f.Mailbox, &f.Seen, &f.Flagged); err != nil {
			return nil, err
		}
		list = append(list, f)
	}
	return list, rows.Err()
}

// SaveFilter changes a filter, or adds one if the ID is 0, and returns its ID.
func (a *Account) SaveFilter(ctx context.Context, f MailFilter) (int64, error) {
	for _, s := range []*string{&f.Sender, &f.Recipients, &f.Subject, &f.Body} {
		*s = strings.TrimSpace(clean(*s))
	}
	if f.Sender+f.Recipients+f.Subject+f.Body == "" || (f.Mailbox == 0 && !f.Seen && !f.Flagged) {
		return 0, ErrEmptyFilter
	}
	err := a.update(ctx, func(tx *sql.Tx) error {
		if f.Mailbox != 0 {
			list, err := mailboxes(ctx, tx)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(list, func(m Mailbox) bool { return m.ID == f.Mailbox }) {
				return ErrNoMailbox
			}
		}
		err := tx.QueryRowContext(ctx, `INSERT INTO filter (id, sender, recipients, subject, body, mailbox, seen, flagged)
			SELECT nullif(?1, 0), ?2, ?3, ?4, ?5, nullif(?6, 0), ?7, ?8 WHERE ?1 = 0 OR EXISTS (SELECT 1 FROM filter WHERE id = ?1)
			ON CONFLICT (id) DO UPDATE SET sender = excluded.sender, recipients = excluded.recipients, subject = excluded.subject,
				body = excluded.body, mailbox = excluded.mailbox, seen = excluded.seen, flagged = excluded.flagged
			RETURNING id`, f.ID, f.Sender, f.Recipients, f.Subject, f.Body, f.Mailbox, f.Seen, f.Flagged).Scan(&f.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoFilter
		}
		return err
	})
	return f.ID, err
}

func (a *Account) DeleteFilter(ctx context.Context, id int64) error {
	return a.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM filter WHERE id = ?`, id)
		return err
	})
}

// sortNew applies all filters to a message for the inbox. If several want to
// move it, the first one decides.
func sortNew(ctx context.Context, tx *sql.Tx, m info, inbox int64) (mailbox int64, flags []string, err error) {
	list, err := filters(ctx, tx)
	if err != nil {
		return 0, nil, err
	}
	for _, f := range list {
		if !f.matches(m) {
			continue
		}
		if mailbox == 0 {
			mailbox = f.Mailbox
		}
		flags = MergeFlags(flags, AddFlags, f.flags())
	}
	if mailbox == 0 {
		mailbox = inbox
	}
	return mailbox, flags, nil
}

// ApplyFilter handles the mail that is in the inbox already, and returns how
// many messages matched.
func (a *Account) ApplyFilter(ctx context.Context, id int64) (int, error) {
	list, err := a.Filters(ctx)
	if err != nil {
		return 0, err
	}
	i := slices.IndexFunc(list, func(f MailFilter) bool { return f.ID == id })
	if i < 0 {
		return 0, ErrNoFilter
	}
	f := list[i]
	messages, err := a.Messages(ctx, Inbox)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for _, m := range messages {
		in := info{sender: m.Sender, recipients: m.Recipients, subject: m.Subject}
		if f.Body != "" {
			// The search index cannot give its text back.
			raw, err := a.OpenBlob(m.Blob)
			if IsGone(err) {
				continue
			} else if err != nil {
				return 0, err
			}
			in = parse(raw)
			_ = raw.Close()
		}
		if f.matches(in) {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	inbox := messages[0].Mailbox
	if err := a.UpdateFlags(ctx, inbox, ids, AddFlags, f.flags()); err != nil {
		return 0, err
	}
	if f.Mailbox == 0 {
		return len(ids), nil
	}
	boxes, err := a.Mailboxes(ctx)
	if err != nil {
		return 0, err
	}
	for _, m := range boxes {
		if m.ID == f.Mailbox {
			_, _, err = a.Move(ctx, inbox, ids, m.Path)
		}
	}
	return len(ids), err
}
