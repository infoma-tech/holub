package store

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"slices"
	"time"
)

// Threads returns the ids of the threads in a mailbox, newest first.
func (a *Account) Threads(ctx context.Context, mailbox int64, limit int) ([]int64, error) {
	return queryIDs(ctx, a.db, `SELECT thread FROM message WHERE mailbox = ?
		GROUP BY thread ORDER BY max(received_at) DESC, max(id) DESC LIMIT ?`, mailbox, limit)
}

// ThreadMessages returns the messages of some threads in all mailboxes, oldest
// first.
func (a *Account) ThreadMessages(ctx context.Context, threads []int64) ([]Message, error) {
	return a.messages(ctx, `SELECT `+messageColumns+` FROM message m
		WHERE m.thread IN (SELECT value FROM json_each(?)) ORDER BY m.received_at, m.id`, encodeIDs(threads))
}

// State returns a number that grows with every change to the account.
func (a *Account) State(ctx context.Context) (state int64, err error) {
	err = a.db.QueryRowContext(ctx, `SELECT coalesce(max(modseq), 0) FROM change`).Scan(&state)
	return state, err
}

// Correspondents returns the From or To and Cc headers of the newest messages
// that the user received or sent, to suggest addresses from.
func (a *Account) Correspondents(ctx context.Context, limit int) ([]string, error) {
	var all []string
	for _, query := range []string{
		`SELECT recipients FROM message WHERE mailbox = (SELECT id FROM mailbox WHERE role = 'sent') ORDER BY uid DESC LIMIT ?`,
		`SELECT sender FROM message WHERE mailbox = (SELECT id FROM mailbox WHERE role = 'inbox') ORDER BY uid DESC LIMIT ?`,
	} {
		list, err := queryStrings(ctx, a.db, query, limit)
		if err != nil {
			return nil, err
		}
		all = append(all, list...)
	}
	return all, nil
}

// SaveDraft stores a message in Drafts and returns its id. A draft with the same
// Message-ID is replaced and keeps its id. If the message was sent in the
// meantime, the error is ErrSent.
func (a *Account) SaveDraft(ctx context.Context, raw io.Reader) (id int64, err error) {
	m, err := a.stage(raw)
	if err != nil {
		return 0, err
	}
	defer m.discard()
	if m.info.messageID == "" {
		return 0, errors.New("a draft needs a Message-ID")
	}
	var replaced []string
	err = a.update(ctx, func(tx *sql.Tx) error {
		if err := checkUnsent(ctx, tx, m.info.messageID); err != nil {
			return err
		}
		mailbox, err := mailboxWithRole(ctx, tx, Drafts)
		if err != nil {
			return err
		}
		var blob string
		err = tx.QueryRowContext(ctx, `SELECT id, blob FROM message WHERE mailbox = ? AND message_id = ?`, mailbox, m.info.messageID).Scan(&id, &blob)
		if errors.Is(err, sql.ErrNoRows) {
			uid, err := a.insert(ctx, tx, m, mailbox, []string{`\Draft`, `\Seen`}, time.Now())
			if err != nil {
				return err
			}
			return tx.QueryRowContext(ctx, `SELECT id FROM message WHERE mailbox = ? AND uid = ?`, mailbox, uid).Scan(&id)
		} else if err != nil {
			return err
		}
		replaced = []string{blob}
		return a.replace(ctx, tx, id, mailbox, m)
	})
	if err != nil {
		return 0, err
	}
	return id, a.dropBlobs(ctx, replaced)
}

// ErrSent says that a message written here was already sent.
var ErrSent = errors.New("the message was already sent")

func checkUnsent(ctx context.Context, tx *sql.Tx, messageID string) error {
	var sent bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM message WHERE message_id = ? AND submitted_at IS NOT NULL)`, messageID).Scan(&sent)
	if err == nil && sent {
		err = ErrSent
	}
	return err
}

// DiscardDraft deletes the draft with a Message-ID, if there is one.
func (a *Account) DiscardDraft(ctx context.Context, messageID string) error {
	var blobs []string
	err := a.update(ctx, func(tx *sql.Tx) (err error) {
		blobs, err = destroyDrafts(ctx, tx, messageID)
		return err
	})
	if err != nil {
		return err
	}
	return a.dropBlobs(ctx, blobs)
}

func destroyDrafts(ctx context.Context, tx *sql.Tx, messageID string) (blobs []string, err error) {
	mailbox, err := mailboxWithRole(ctx, tx, Drafts)
	if err != nil {
		return nil, err
	}
	return destroy(ctx, tx, `mailbox = ? AND message_id = ? AND message_id != ''`, mailbox, messageID)
}

// replace gives a message new content. It also gets a new UID, because IMAP
// clients never fetch the content of a UID twice.
func (a *Account) replace(ctx context.Context, tx *sql.Tx, id, mailbox int64, m *staged) error {
	if err := m.keep(); err != nil {
		return err
	}
	if _, err := moveMessage(ctx, tx, id, mailbox); err != nil {
		return err
	}
	in := m.info
	_, err := tx.ExecContext(ctx, `UPDATE message SET blob = ?, size = ?, message_id = ?, subject = ?, sender = ?, recipients = ?,
		sent_at = ?, received_at = ?, preview = ?, attachments = ? WHERE id = ?`,
		m.blob, m.size, in.messageID, in.subject, in.sender, in.recipients, nullTime(in.date), time.Now().Unix(), preview(in.text), in.attachments, id)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM search WHERE rowid = ?`, id); err != nil {
		return err
	}
	return index(ctx, tx, id, in)
}

// Destroy deletes messages of a mailbox for good.
func (a *Account) Destroy(ctx context.Context, mailbox int64, ids []int64) error {
	var blobs []string
	err := a.update(ctx, func(tx *sql.Tx) (err error) {
		blobs, err = destroy(ctx, tx, `mailbox = ? AND id IN (SELECT value FROM json_each(?))`, mailbox, encodeIDs(ids))
		return err
	})
	if err != nil {
		return err
	}
	return a.dropBlobs(ctx, blobs)
}

func (m Message) Seen() bool           { return m.Has(`\Seen`) }
func (m Message) Has(flag string) bool { return slices.Contains(m.Flags, flag) }
