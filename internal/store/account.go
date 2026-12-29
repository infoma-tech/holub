package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Role is the purpose of a mailbox, named as in JMAP.
type Role string

const (
	Inbox Role = "inbox"
	Junk  Role = "junk"
)

// Account is one mail account: its database and its raw messages.
type Account struct {
	dir string
	db  *sql.DB
	// write serializes writers here, where they queue fairly, and not in
	// SQLite, which polls.
	write sync.Mutex
}

type Message struct {
	ID         int64
	UID        int64
	Blob       string // names the raw message, see OpenBlob
	Size       int64
	Thread     int64
	Subject    string
	Sender     string
	Recipients string
	ReceivedAt time.Time
}

func openAccount(ctx context.Context, dir string, create bool) (*Account, error) {
	if create {
		if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0o700); err != nil {
			return nil, err
		}
	}
	db, err := openDB(ctx, filepath.Join(dir, "mail.db"), "account", create)
	if err != nil {
		return nil, err
	}
	return &Account{dir: dir, db: db}, nil
}

// Deliver stores a raw message in the mailbox with the given role. When it
// returns without an error, the message is on disk.
func (a *Account) Deliver(ctx context.Context, role Role, raw io.Reader, receivedAt time.Time) error {
	blob, size, err := a.writeBlob(raw)
	if err != nil {
		return fmt.Errorf("write message: %w", err)
	}
	f, err := a.OpenBlob(blob)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info := parse(f)

	a.write.Lock()
	defer a.write.Unlock()
	return inTx(ctx, a.db, func(tx *sql.Tx) error {
		var mailbox, uid int64
		err := tx.QueryRowContext(ctx, `UPDATE mailbox SET uidnext = uidnext + 1 WHERE role = ? RETURNING id, uidnext - 1`, role).Scan(&mailbox, &uid)
		if err != nil {
			return fmt.Errorf("mailbox %s: %w", role, err)
		}
		var sentAt sql.NullInt64
		if !info.date.IsZero() {
			sentAt = sql.NullInt64{Int64: info.date.Unix(), Valid: true}
		}
		// The change needs the message's id and the message needs the change's
		// modseq, so the message gets its modseq and thread afterwards.
		res, err := tx.ExecContext(ctx, `INSERT INTO message
			(mailbox, uid, blob, size, thread, message_id, subject, sender, recipients, sent_at, received_at, modseq)
			VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, 0)`,
			mailbox, uid, blob, size, info.messageID, info.subject, info.sender, info.recipients, sentAt, receivedAt.Unix())
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		thread, err := findThread(ctx, tx, info.references)
		if err != nil {
			return err
		}
		if thread == 0 {
			thread = id
		}
		res, err = tx.ExecContext(ctx, `INSERT INTO change (kind, object, action) VALUES ('message', ?, 'create')`, id)
		if err != nil {
			return err
		}
		modseq, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE message SET thread = ?, modseq = ? WHERE id = ?`, thread, modseq, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO search (rowid, subject, sender, recipients, body) VALUES (?, ?, ?, ?, ?)`,
			id, info.subject, info.sender, info.recipients, info.text)
		return err
	})
}

// findThread returns the thread of the newest message that the references
// name, or 0.
func findThread(ctx context.Context, tx *sql.Tx, references []string) (int64, error) {
	if len(references) == 0 {
		return 0, nil
	}
	list, err := json.Marshal(references)
	if err != nil {
		return 0, err
	}
	var thread int64
	err = tx.QueryRowContext(ctx, `SELECT thread FROM message
		WHERE message_id != '' AND message_id IN (SELECT value FROM json_each(?)) ORDER BY id DESC LIMIT 1`, string(list)).Scan(&thread)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return thread, err
}

const messageColumns = `m.id, m.uid, m.blob, m.size, m.thread, m.subject, m.sender, m.recipients, m.received_at`

// Messages lists the messages of the mailbox with the given role by UID.
func (a *Account) Messages(ctx context.Context, role Role) ([]Message, error) {
	return a.messages(ctx, `SELECT `+messageColumns+` FROM message m JOIN mailbox b ON b.id = m.mailbox WHERE b.role = ? ORDER BY m.uid`, role)
}

// Search returns the newest messages that contain every word of the query. The
// last word may be incomplete.
func (a *Account) Search(ctx context.Context, query string, limit int) ([]Message, error) {
	words := strings.Fields(query)
	if len(words) == 0 {
		return nil, nil
	}
	// Quoted, so that nothing in the query is taken for FTS5 syntax.
	for i, w := range words {
		words[i] = `"` + strings.ReplaceAll(w, `"`, `""`) + `"`
	}
	return a.messages(ctx, `SELECT `+messageColumns+` FROM search JOIN message m ON m.id = search.rowid
		WHERE search MATCH ? ORDER BY m.id DESC LIMIT ?`, strings.Join(words, " ")+"*", limit)
}

func (a *Account) messages(ctx context.Context, query string, args ...any) ([]Message, error) {
	rows, err := a.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []Message
	for rows.Next() {
		var m Message
		var received int64
		if err := rows.Scan(&m.ID, &m.UID, &m.Blob, &m.Size, &m.Thread, &m.Subject, &m.Sender, &m.Recipients, &received); err != nil {
			return nil, err
		}
		m.ReceivedAt = time.Unix(received, 0)
		list = append(list, m)
	}
	return list, rows.Err()
}

func (a *Account) blobPath(blob string) string {
	return filepath.Join(a.dir, "blobs", blob[:2], blob)
}

// OpenBlob opens a raw message.
func (a *Account) OpenBlob(blob string) (*os.File, error) {
	return os.Open(a.blobPath(blob))
}

// writeBlob stores content under its SHA-256 and syncs it to disk, so that the
// rows committed later never refer to a missing file.
func (a *Account) writeBlob(content io.Reader) (blob string, size int64, err error) {
	root := filepath.Join(a.dir, "blobs")
	f, err := os.CreateTemp(root, "tmp-")
	if err != nil {
		return "", 0, err
	}
	defer func() {
		_ = f.Close()
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	h := sha256.New()
	if size, err = io.Copy(io.MultiWriter(f, h), content); err != nil {
		return "", 0, err
	}
	if err := f.Sync(); err != nil {
		return "", 0, err
	}
	blob = hex.EncodeToString(h.Sum(nil))
	dir := filepath.Dir(a.blobPath(blob))
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", 0, err
	}
	if err := os.Rename(f.Name(), a.blobPath(blob)); err != nil {
		return "", 0, err
	}
	if err := syncDir(dir); err != nil {
		return "", 0, err
	}
	return blob, size, syncDir(root)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
