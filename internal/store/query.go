package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// Filter selects messages. A message has to meet everything that is set.
type Filter struct {
	Mailbox      int64
	NotMailboxes []int64 // in another one than these
	Before       time.Time
	After        time.Time // or at that time
	MinSize      int64
	MaxSize      int64 // smaller than this
	Flag         string
	NotFlag      string
	AllInThread  string // a flag
	SomeInThread string
	NoneInThread string
	Attachments  *bool

	Text, Sender, Recipients, Subject, Body string // words that begin like this

	Any [][]Filter // of each group, at least one
	Not []Filter   // none of these
}

type Order struct {
	By         string // a column of the table message
	Flag       string // or messages with this flag
	Descending bool
}

// Found is a message that a query found.
type Found struct{ ID, Thread int64 }

// Query returns the messages that meet the filter, newest first or as ordered.
func (a *Account) Query(ctx context.Context, f Filter, order []Order) ([]Found, error) {
	where, args := f.sql()
	by := ""
	for _, o := range order {
		if o.Flag != "" {
			by += "instr(m.flags, ?) > 0"
			args = append(args, flagText(o.Flag))
		} else {
			by += "m." + o.By
		}
		if o.Descending {
			by += " DESC"
		}
		by += ", "
	}
	if by == "" {
		by = "m.received_at DESC, "
	}
	rows, err := a.db.QueryContext(ctx, `SELECT m.id, m.thread FROM message m WHERE `+where+` ORDER BY `+by+`m.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []Found
	for rows.Next() {
		var f Found
		if err := rows.Scan(&f.ID, &f.Thread); err != nil {
			return nil, err
		}
		list = append(list, f)
	}
	return list, rows.Err()
}

// flagText is how a flag stands in the column flags.
func flagText(flag string) string {
	b, _ := json.Marshal(flag)
	return string(b)
}

func (f Filter) sql() (where string, args []any) {
	parts := []string{"1"}
	add := func(condition string, values ...any) {
		parts = append(parts, condition)
		args = append(args, values...)
	}
	if f.Mailbox != 0 {
		add("m.mailbox = ?", f.Mailbox)
	}
	if len(f.NotMailboxes) > 0 {
		add("m.mailbox NOT IN (SELECT value FROM json_each(?))", encodeIDs(f.NotMailboxes))
	}
	if !f.Before.IsZero() {
		add("m.received_at < ?", f.Before.Unix())
	}
	if !f.After.IsZero() {
		add("m.received_at >= ?", f.After.Unix())
	}
	if f.MinSize != 0 {
		add("m.size >= ?", f.MinSize)
	}
	if f.MaxSize != 0 {
		add("m.size < ?", f.MaxSize)
	}
	if f.Flag != "" {
		add("instr(m.flags, ?) > 0", flagText(f.Flag))
	}
	if f.NotFlag != "" {
		add("instr(m.flags, ?) = 0", flagText(f.NotFlag))
	}
	if f.AllInThread != "" {
		add("m.thread NOT IN (SELECT thread FROM message WHERE instr(flags, ?) = 0)", flagText(f.AllInThread))
	}
	if f.SomeInThread != "" {
		add("m.thread IN (SELECT thread FROM message WHERE instr(flags, ?) > 0)", flagText(f.SomeInThread))
	}
	if f.NoneInThread != "" {
		add("m.thread NOT IN (SELECT thread FROM message WHERE instr(flags, ?) > 0)", flagText(f.NoneInThread))
	}
	if f.Attachments != nil {
		add("m.attachments = ?", *f.Attachments)
	}
	for _, t := range []struct{ column, text string }{{"", f.Text}, {"sender", f.Sender}, {"recipients", f.Recipients}, {"subject", f.Subject}, {"body", f.Body}} {
		if t.text == "" {
			continue
		}
		if words := matchWords(t.text); words == "" {
			add("0") // nothing to look up
		} else if t.column == "" {
			add("m.id IN (SELECT rowid FROM search WHERE search MATCH ?)", words)
		} else {
			add("m.id IN (SELECT rowid FROM search WHERE search MATCH ?)", t.column+" : ("+words+")")
		}
	}
	for _, group := range f.Any {
		any := []string{"0"}
		for _, g := range group {
			where, values := g.sql()
			any = append(any, where)
			args = append(args, values...)
		}
		parts = append(parts, "("+strings.Join(any, " OR ")+")")
	}
	for _, g := range f.Not {
		where, values := g.sql()
		add("NOT "+where, values...)
	}
	return "(" + strings.Join(parts, " AND ") + ")", args
}

// matchWords writes a query for the search table: all words, and all phrases in
// double quotes.
func matchWords(text string) string {
	var out []string
	for i, piece := range strings.Split(text, `"`) {
		words := []string{piece}
		if i%2 == 0 {
			words = strings.Fields(piece)
		}
		for _, w := range words {
			if strings.ContainsFunc(w, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) {
				out = append(out, `"`+w+`"*`)
			}
		}
	}
	return strings.Join(out, " AND ")
}

// Count has the numbers that JMAP shows for a mailbox. Drafts are never unread.
type Count struct {
	Messages, Unread, Threads, UnreadThreads int64
}

func (a *Account) Counts(ctx context.Context) (map[int64]Count, error) {
	const unread = `(instr(flags, '"\\Seen"') = 0 AND instr(flags, '"\\Draft"') = 0)`
	rows, err := a.db.QueryContext(ctx, `SELECT mailbox, count(*), sum(`+unread+`), count(DISTINCT thread),
		count(DISTINCT CASE WHEN thread IN (SELECT thread FROM message WHERE `+unread+`) THEN thread END) FROM message GROUP BY mailbox`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	counts := map[int64]Count{}
	for rows.Next() {
		var id int64
		var c Count
		if err := rows.Scan(&id, &c.Messages, &c.Unread, &c.Threads, &c.UnreadThreads); err != nil {
			return nil, err
		}
		counts[id] = c
	}
	return counts, rows.Err()
}

// LogEntry is a line of the change log.
type LogEntry struct {
	State   int64
	Mailbox bool // or else a message
	Object  int64
	Action  string // create, update or destroy
	Exists  bool   // now
	Thread  int64  // of a message; 0 if it is not known any more
}

// Log returns what happened after a state.
func (a *Account) Log(ctx context.Context, since int64) ([]LogEntry, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT c.modseq, c.kind = 'mailbox', c.object, c.action, coalesce(m.id, b.id) IS NOT NULL, coalesce(m.thread, nullif(c.thread, 0),
			(SELECT max(thread) FROM change d WHERE d.kind = 'message' AND d.object = c.object AND d.modseq > c.modseq), 0)
		FROM change c LEFT JOIN message m ON c.kind = 'message' AND m.id = c.object LEFT JOIN mailbox b ON c.kind = 'mailbox' AND b.id = c.object
		WHERE c.modseq > ? ORDER BY c.modseq`, since)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []LogEntry
	for rows.Next() {
		var e LogEntry
		if err := rows.Scan(&e.State, &e.Mailbox, &e.Object, &e.Action, &e.Exists, &e.Thread); err != nil {
			return nil, err
		}
		list = append(list, e)
	}
	return list, rows.Err()
}

// Add stores a message in a mailbox.
func (a *Account) Add(ctx context.Context, mailbox int64, raw io.Reader, flags []string, receivedAt time.Time) (Message, error) {
	m, err := a.stage(raw)
	if err != nil {
		return Message{}, err
	}
	defer m.discard()
	var id int64
	err = a.update(ctx, func(tx *sql.Tx) error {
		id, _, err = a.insert(ctx, tx, m, mailbox, MergeFlags(nil, AddFlags, flags), receivedAt)
		return err
	})
	if err != nil {
		return Message{}, err
	}
	list, err := a.MessagesByID(ctx, []int64{id})
	if err != nil {
		return Message{}, err
	} else if len(list) == 0 {
		return Message{}, fmt.Errorf("message %d: %w", id, os.ErrNotExist)
	}
	return list[0], nil
}

// Modify changes the flags and the mailbox of a message, both or neither. The
// change function gets the present ones. If the message is gone, IsGone is true
// for the error.
func (a *Account) Modify(ctx context.Context, id int64, change func(mailbox int64, flags []string) (int64, []string, error)) error {
	return a.update(ctx, func(tx *sql.Tx) error {
		var mailbox int64
		var old string
		err := tx.QueryRowContext(ctx, `SELECT mailbox, flags FROM message WHERE id = ?`, id).Scan(&mailbox, &old)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				err = fmt.Errorf("message %d: %w", id, os.ErrNotExist)
			}
			return err
		}
		list, err := decodeFlags(old)
		if err != nil {
			return err
		}
		dest, flags, err := change(mailbox, list)
		if err != nil {
			return err
		}
		if updated := encodeFlags(MergeFlags(nil, AddFlags, flags)); updated != old {
			modseq, err := logChange(ctx, tx, "message", id, "update")
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE message SET flags = ?, modseq = ? WHERE id = ?`, updated, modseq, id); err != nil {
				return err
			}
		}
		if dest != mailbox {
			_, err = moveMessage(ctx, tx, id, dest)
		}
		return err
	})
}

// uploadsFor is how long a file that nothing uses is kept.
const uploadsFor = 24 * time.Hour

// maxUploads is how many bytes such files may take in an account.
const maxUploads = 500 << 20

var ErrUploads = errors.New("too many files were uploaded and not used")

// SaveUpload keeps a file for messages that will be written soon, and returns
// its name.
func (a *Account) SaveUpload(r io.Reader) (name string, size int64, err error) {
	dir := filepath.Join(a.dir, "uploads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, err
	}
	old, err := os.ReadDir(dir)
	if err != nil {
		return "", 0, err
	}
	total := int64(0)
	for _, f := range old {
		if info, err := f.Info(); err != nil {
			continue
		} else if time.Since(info.ModTime()) > uploadsFor {
			_ = os.Remove(filepath.Join(dir, f.Name()))
		} else {
			total += info.Size()
		}
	}
	if total > maxUploads {
		return "", 0, ErrUploads
	}
	f, err := os.CreateTemp(dir, "u")
	if err != nil {
		return "", 0, err
	}
	size, err = io.Copy(f, r)
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", 0, err
	}
	return filepath.Base(f.Name()), size, nil
}

// OpenUpload opens a file by the name that SaveUpload gave it.
func (a *Account) OpenUpload(name string) (*os.File, error) {
	if name == "" || strings.Trim(name, "u0123456789") != "" {
		return nil, os.ErrNotExist
	}
	return os.Open(filepath.Join(a.dir, "uploads", name))
}
