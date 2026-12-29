package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Entry is what a mail client has to know of every message in a mailbox.
type Entry struct {
	ID    int64
	UID   uint32
	Flags []string
}

// Change is the present state of a message that changed.
type Change struct {
	Entry
	Mailbox int64 // 0 if the message is gone
}

// Entries lists a mailbox by UID. The state is what Changes continues from.
func (a *Account) Entries(ctx context.Context, mailbox int64) (list []Entry, state int64, err error) {
	// The state first: a change in between is then seen twice, not missed.
	if err := a.db.QueryRowContext(ctx, `SELECT coalesce(max(modseq), 0) FROM change`).Scan(&state); err != nil {
		return nil, 0, err
	}
	rows, err := a.db.QueryContext(ctx, `SELECT id, uid, flags FROM message WHERE mailbox = ? ORDER BY uid`, mailbox)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var e Entry
		var flags string
		if err := rows.Scan(&e.ID, &e.UID, &flags); err != nil {
			return nil, 0, err
		}
		if e.Flags, err = decodeFlags(flags); err != nil {
			return nil, 0, err
		}
		list = append(list, e)
	}
	return list, state, rows.Err()
}

// Changes returns the messages that changed after a state, and the new state.
func (a *Account) Changes(ctx context.Context, since int64) (list []Change, state int64, err error) {
	rows, err := a.db.QueryContext(ctx, `SELECT c.modseq, c.object, coalesce(m.mailbox, 0), coalesce(m.uid, 0), coalesce(m.flags, '[]')
		FROM change c LEFT JOIN message m ON m.id = c.object WHERE c.modseq > ? AND c.kind = 'message' ORDER BY c.modseq`, since)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	state = since
	for rows.Next() {
		var c Change
		var flags string
		if err := rows.Scan(&state, &c.ID, &c.Mailbox, &c.UID, &flags); err != nil {
			return nil, 0, err
		}
		if c.Flags, err = decodeFlags(flags); err != nil {
			return nil, 0, err
		}
		list = append(list, c)
	}
	return list, state, rows.Err()
}

// MessagesByID returns those of the messages that still exist, by UID.
func (a *Account) MessagesByID(ctx context.Context, ids []int64) ([]Message, error) {
	return a.messages(ctx, `SELECT `+messageColumns+` FROM message m WHERE m.id IN (SELECT value FROM json_each(?)) ORDER BY m.uid`, encodeIDs(ids))
}

// Match returns the messages of a mailbox that contain a phrase, whose last
// word may be incomplete, in the body or, if anywhere is set, also in the
// subject, sender or recipients.
func (a *Account) Match(ctx context.Context, mailbox int64, phrase string, anywhere bool) (map[int64]bool, error) {
	found := map[int64]bool{}
	if !strings.ContainsFunc(phrase, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) {
		return found, nil // no word to look up
	}
	query := `"` + strings.ReplaceAll(phrase, `"`, `""`) + `"*`
	if !anywhere {
		query = "body : " + query
	}
	ids, err := queryIDs(ctx, a.db, `SELECT m.id FROM search JOIN message m ON m.id = search.rowid WHERE search MATCH ? AND m.mailbox = ?`, query, mailbox)
	for _, id := range ids {
		found[id] = true
	}
	return found, err
}

type FlagOp int

const (
	SetFlags FlagOp = iota
	AddFlags
	RemoveFlags
)

// UpdateFlags changes the flags of messages that are still in the mailbox.
func (a *Account) UpdateFlags(ctx context.Context, mailbox int64, ids []int64, op FlagOp, flags []string) error {
	if len(ids) == 0 {
		return nil
	}
	return a.update(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			var old string
			err := tx.QueryRowContext(ctx, `SELECT flags FROM message WHERE id = ? AND mailbox = ?`, id, mailbox).Scan(&old)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			} else if err != nil {
				return err
			}
			list, err := decodeFlags(old)
			if err != nil {
				return err
			}
			updated := encodeFlags(MergeFlags(list, op, flags))
			if updated == old {
				continue
			}
			modseq, err := logChange(ctx, tx, "message", id, "update")
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE message SET flags = ?, modseq = ? WHERE id = ?`, updated, modseq, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// MergeFlags returns the flags after an operation, sorted.
func MergeFlags(old []string, op FlagOp, flags []string) []string {
	var out []string
	if op != SetFlags {
		out = slices.Clone(old)
	}
	for _, f := range flags {
		f, ok := canonicalFlag(f)
		if !ok {
			continue
		}
		i := slices.Index(out, f)
		switch {
		case op == RemoveFlags && i >= 0:
			out = slices.Delete(out, i, i+1)
		case op != RemoveFlags && i < 0:
			out = append(out, f)
		}
	}
	slices.Sort(out)
	return out
}

// canonicalFlag gives a flag one spelling, because case does not matter in
// flags. Of those with a backslash only the ones of the standard exist.
func canonicalFlag(f string) (string, bool) {
	f = strings.ToLower(f)
	if !strings.HasPrefix(f, `\`) {
		return f, f != ""
	}
	switch f {
	case `\seen`, `\answered`, `\flagged`, `\deleted`, `\draft`:
		return f[:1] + strings.ToUpper(f[1:2]) + f[2:], true
	}
	return "", false
}

func encodeFlags(flags []string) string {
	if len(flags) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(flags) // strings always encode
	return string(b)
}

func decodeFlags(s string) (flags []string, err error) {
	if s == "[]" {
		return nil, nil
	}
	err = json.Unmarshal([]byte(s), &flags)
	return flags, err
}

func encodeIDs(ids []int64) string {
	b, _ := json.Marshal(ids) // numbers always encode
	return string(b)
}

// Moved is a message that got a new UID, because it or a copy went to another
// mailbox.
type Moved struct {
	From, To uint32
}

// Move moves the messages that are still in the mailbox to the one at path.
// They keep their ids.
func (a *Account) Move(ctx context.Context, mailbox int64, ids []int64, path string) (dest Mailbox, moved []Moved, err error) {
	return a.transfer(ctx, mailbox, ids, path, func(ctx context.Context, tx *sql.Tx, id, dest int64) (uint32, error) {
		return moveMessage(ctx, tx, id, dest)
	})
}

// Copy copies the messages that are still in the mailbox to the one at path.
func (a *Account) Copy(ctx context.Context, mailbox int64, ids []int64, path string) (dest Mailbox, copied []Moved, err error) {
	return a.transfer(ctx, mailbox, ids, path, a.copyMessage)
}

func (a *Account) transfer(ctx context.Context, mailbox int64, ids []int64, path string, one func(ctx context.Context, tx *sql.Tx, id, dest int64) (uint32, error)) (dest Mailbox, done []Moved, err error) {
	err = a.update(ctx, func(tx *sql.Tx) error {
		if dest, err = findMailbox(ctx, tx, path); err != nil {
			return err
		}
		for _, id := range ids {
			var m Moved
			err := tx.QueryRowContext(ctx, `SELECT uid FROM message WHERE id = ? AND mailbox = ?`, id, mailbox).Scan(&m.From)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			} else if err != nil {
				return err
			}
			if m.To, err = one(ctx, tx, id, dest.ID); err != nil {
				return err
			}
			done = append(done, m)
		}
		return nil
	})
	return dest, done, err
}

func moveMessage(ctx context.Context, tx *sql.Tx, id, dest int64) (uint32, error) {
	uid, err := nextUID(ctx, tx, dest)
	if err != nil {
		return 0, err
	}
	modseq, err := logChange(ctx, tx, "message", id, "update")
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE message SET mailbox = ?, uid = ?, modseq = ? WHERE id = ?`, dest, uid, modseq, id)
	return uid, err
}

func (a *Account) copyMessage(ctx context.Context, tx *sql.Tx, id, dest int64) (uint32, error) {
	var blob, flags string
	var size, thread, receivedAt int64
	err := tx.QueryRowContext(ctx, `SELECT blob, size, thread, flags, received_at FROM message WHERE id = ?`, id).Scan(&blob, &size, &thread, &flags, &receivedAt)
	if err != nil {
		return 0, err
	}
	list, err := decodeFlags(flags)
	if err != nil {
		return 0, err
	}
	// The search index cannot give its text back, so read the message again.
	f, err := a.OpenBlob(blob)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	_, uid, err := insertRow(ctx, tx, parse(f), blob, size, dest, list, thread, receivedAt)
	return uid, err
}

// Expunge destroys those of the messages that are in the mailbox and still
// have the \Deleted flag.
func (a *Account) Expunge(ctx context.Context, mailbox int64, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	var blobs []string
	err := a.update(ctx, func(tx *sql.Tx) (err error) {
		blobs, err = destroy(ctx, tx, `mailbox = ? AND id IN (SELECT value FROM json_each(?)) AND instr(flags, '"\\Deleted"') > 0`, mailbox, encodeIDs(ids))
		return err
	})
	if err != nil {
		return err
	}
	return a.dropBlobs(ctx, blobs)
}

// destroy deletes the messages that meet a condition, and returns their blobs
// for dropBlobs.
func destroy(ctx context.Context, tx *sql.Tx, where string, args ...any) (blobs []string, err error) {
	ids, err := queryIDs(ctx, tx, `SELECT id FROM message WHERE `+where+` ORDER BY uid`, args...)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		var blob string
		var thread int64
		if err := tx.QueryRowContext(ctx, `DELETE FROM message WHERE id = ? RETURNING blob, thread`, id).Scan(&blob, &thread); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM search WHERE rowid = ?`, id); err != nil {
			return nil, err
		}
		if _, err := logThread(ctx, tx, "message", id, "destroy", thread); err != nil {
			return nil, err
		}
		blobs = append(blobs, blob)
	}
	return blobs, nil
}

// IsGone tells whether an error means that a message was just destroyed.
func IsGone(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// nullTime is the opposite of unixTime.
func nullTime(t time.Time) sql.NullInt64 { return sql.NullInt64{Int64: t.Unix(), Valid: !t.IsZero()} }

// unixTime returns the zero time for a missing value.
func unixTime(t sql.NullInt64) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	return time.Unix(t.Int64, 0).UTC()
}
