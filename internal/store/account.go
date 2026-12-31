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
	Inbox   Role = "inbox"
	Drafts  Role = "drafts"
	Sent    Role = "sent"
	Archive Role = "archive"
	Junk    Role = "junk"
	Trash   Role = "trash"
)

// Account is one mail account: its database and its raw messages.
type Account struct {
	dir string
	db  *sql.DB
	// write serializes writers here, where they queue fairly, and not in
	// SQLite, which polls.
	write sync.Mutex

	watch    sync.Mutex
	watchers map[chan struct{}]struct{}
}

type Message struct {
	ID          int64
	Mailbox     int64
	UID         uint32
	Flags       []string
	Blob        string // names the raw message, see OpenBlob
	Size        int64
	Thread      int64
	MessageID   string // without angle brackets
	Subject     string
	Sender      string
	Recipients  string
	SentAt      time.Time // from the Date header; zero if missing
	ReceivedAt  time.Time
	Preview     string // the first words of the text
	Attachments bool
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
	return &Account{dir: dir, db: db, watchers: map[chan struct{}]struct{}{}}, nil
}

// Deliver stores a raw message in the mailbox with the given role, or where the
// filters want it if that is the inbox. When it returns without an error, the message is on disk.
func (a *Account) Deliver(ctx context.Context, role Role, raw io.Reader, receivedAt time.Time) error {
	m, err := a.stage(raw)
	if err != nil {
		return err
	}
	defer m.discard()
	return a.update(ctx, func(tx *sql.Tx) error {
		mailbox, err := mailboxWithRole(ctx, tx, role)
		if err != nil {
			return err
		}
		var flags []string
		if role == Inbox {
			if mailbox, flags, err = sortNew(ctx, tx, m.info, mailbox); err != nil {
				return err
			}
		}
		_, _, err = a.insert(ctx, tx, m, mailbox, flags, receivedAt)
		return err
	})
}

func mailboxWithRole(ctx context.Context, tx *sql.Tx, role Role) (int64, error) {
	var id int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM mailbox WHERE role = ?`, role).Scan(&id); err != nil {
		return 0, fmt.Errorf("mailbox %s: %w", role, err)
	}
	return id, nil
}

// Append stores a raw message in the mailbox at path and returns the mailbox
// and the message's UID.
//
// Submit saves sent mail, and many programs then upload a copy of their own. So
// that the user does not see two, such a copy is not stored again.
func (a *Account) Append(ctx context.Context, path string, raw io.Reader, flags []string, receivedAt time.Time) (m Mailbox, uid uint32, err error) {
	staged, err := a.stage(raw)
	if err != nil {
		return Mailbox{}, 0, err
	}
	defer staged.discard()
	err = a.update(ctx, func(tx *sql.Tx) error {
		if m, err = findMailbox(ctx, tx, path); err != nil {
			return err
		}
		if m.Role == Sent && staged.info.messageID != "" {
			err := tx.QueryRowContext(ctx, `SELECT uid FROM message WHERE mailbox = ? AND message_id = ? AND submitted_at > unixepoch() - 3600`,
				m.ID, staged.info.messageID).Scan(&uid)
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		_, uid, err = a.insert(ctx, tx, staged, m.ID, MergeFlags(nil, AddFlags, flags), receivedAt)
		return err
	})
	return m, uid, err
}

// update runs one write transaction, and wakes those who watch the account.
func (a *Account) update(ctx context.Context, do func(*sql.Tx) error) error {
	a.write.Lock()
	defer a.write.Unlock()
	if err := inTx(ctx, a.db, do); err != nil {
		return err
	}
	a.watch.Lock()
	defer a.watch.Unlock()
	for w := range a.watchers {
		select {
		case w <- struct{}{}:
		default: // it already has a signal waiting
		}
	}
	return nil
}

// Watch returns a channel that gets a value after changes to the account.
func (a *Account) Watch() (changed <-chan struct{}, stop func()) {
	c := make(chan struct{}, 1)
	a.watch.Lock()
	defer a.watch.Unlock()
	a.watchers[c] = struct{}{}
	return c, func() {
		a.watch.Lock()
		defer a.watch.Unlock()
		delete(a.watchers, c)
	}
}

// logChange records that an object changed and returns the account's new state.
func logChange(ctx context.Context, tx *sql.Tx, kind string, object int64, action string) (int64, error) {
	return logThread(ctx, tx, kind, object, action, 0)
}

// logThread also names the thread, which cannot be looked up any more once a
// message is destroyed.
func logThread(ctx context.Context, tx *sql.Tx, kind string, object int64, action string, thread int64) (int64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO change (kind, object, action, thread) VALUES (?, ?, ?, ?)`, kind, object, action, thread)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// nextUID takes a UID of a mailbox.
func nextUID(ctx context.Context, tx *sql.Tx, mailbox int64) (uint32, error) {
	var uid uint32
	err := tx.QueryRowContext(ctx, `UPDATE mailbox SET uidnext = uidnext + 1 WHERE id = ? RETURNING uidnext - 1`, mailbox).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNoMailbox
	}
	return uid, err
}

// insert adds a row for a staged message.
func (a *Account) insert(ctx context.Context, tx *sql.Tx, m *staged, mailbox int64, flags []string, receivedAt time.Time) (id int64, uid uint32, err error) {
	if err := m.keep(); err != nil {
		return 0, 0, err
	}
	thread, err := findThread(ctx, tx, m.info.references)
	if err != nil {
		return 0, 0, err
	}
	return insertRow(ctx, tx, m.info, m.blob, m.size, mailbox, flags, thread, receivedAt.Unix())
}

// insertRow adds a message whose blob is in place. Thread 0 starts a new one.
func insertRow(ctx context.Context, tx *sql.Tx, info info, blob string, size, mailbox int64, flags []string, thread, receivedAt int64) (id int64, uid uint32, err error) {
	uid, err = nextUID(ctx, tx, mailbox)
	if err != nil {
		return 0, 0, err
	}
	// The change needs the message's id and the message needs the change's
	// modseq, so the message gets its modseq and thread afterwards.
	res, err := tx.ExecContext(ctx, `INSERT INTO message
		(mailbox, uid, blob, size, thread, message_id, subject, sender, recipients, sent_at, received_at, flags, preview, attachments, modseq)
		VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		mailbox, uid, blob, size, info.messageID, info.subject, info.sender, info.recipients, nullTime(info.date), receivedAt, encodeFlags(flags),
		preview(info.text), info.attachments)
	if err != nil {
		return 0, 0, err
	}
	id, err = res.LastInsertId()
	if err != nil {
		return 0, 0, err
	}
	if thread == 0 {
		thread = id
	}
	modseq, err := logChange(ctx, tx, "message", id, "create")
	if err != nil {
		return 0, 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE message SET thread = ?, modseq = ? WHERE id = ?`, thread, modseq, id); err != nil {
		return 0, 0, err
	}
	return id, uid, index(ctx, tx, id, info)
}

func index(ctx context.Context, tx *sql.Tx, id int64, info info) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO search (rowid, subject, sender, recipients, body) VALUES (?, ?, ?, ?, ?)`,
		id, info.subject, info.sender, info.recipients, info.text)
	return err
}

// preview returns the first words of a text.
func preview(text string) string {
	if len(text) > 2000 {
		text = strings.ToValidUTF8(text[:2000], "")
	}
	words := []rune(strings.Join(strings.Fields(text), " "))
	return string(words[:min(len(words), 200)])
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

const messageColumns = `m.id, m.uid, m.blob, m.size, m.thread, m.subject, m.sender, m.recipients, m.sent_at, m.received_at,
	m.mailbox, m.flags, m.message_id, m.preview, m.attachments`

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
		var sent sql.NullInt64
		var flags string
		if err := rows.Scan(&m.ID, &m.UID, &m.Blob, &m.Size, &m.Thread, &m.Subject, &m.Sender, &m.Recipients, &sent, &received,
			&m.Mailbox, &flags, &m.MessageID, &m.Preview, &m.Attachments); err != nil {
			return nil, err
		}
		if m.Flags, err = decodeFlags(flags); err != nil {
			return nil, err
		}
		m.ReceivedAt = time.Unix(received, 0).UTC()
		m.SentAt = unixTime(sent)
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

// staged is a message on disk that no row refers to yet.
type staged struct {
	account *Account
	temp    string
	blob    string
	size    int64
	info    info
}

// stage writes a message to a temporary file, synced and parsed. That can take
// long, so it happens outside of any transaction.
func (a *Account) stage(raw io.Reader) (*staged, error) {
	f, err := os.CreateTemp(filepath.Join(a.dir, "blobs"), "tmp-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	m := &staged{account: a, temp: f.Name()}
	h := sha256.New()
	if m.size, err = io.Copy(io.MultiWriter(f, h), raw); err == nil {
		err = f.Sync()
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		m.discard()
		return nil, fmt.Errorf("write message: %w", err)
	}
	m.blob = hex.EncodeToString(h.Sum(nil))
	m.info = parse(f)
	return m, nil
}

func (m *staged) discard() { _ = os.Remove(m.temp) }

// keep gives the file its final name, before the commit of the row that refers
// to it. It runs inside a transaction, so dropBlobs cannot get in between.
func (m *staged) keep() error {
	path := m.account.blobPath(m.blob)
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := os.Rename(m.temp, path); err != nil {
		return err
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	return syncDir(filepath.Dir(dir))
}

// dropBlobs removes the files that no row refers to any more.
func (a *Account) dropBlobs(ctx context.Context, blobs []string) error {
	a.write.Lock()
	defer a.write.Unlock()
	for _, blob := range blobs {
		var used bool
		err := a.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM message WHERE blob = ?) OR EXISTS (SELECT 1 FROM outgoing WHERE blob = ?)`, blob, blob).Scan(&used)
		if err != nil {
			return err
		}
		if used {
			continue
		}
		if err := os.Remove(a.blobPath(blob)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
