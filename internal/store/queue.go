package store

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
)

// Submission is a message that the account's owner sends.
type Submission struct {
	ID         string
	Copy       io.Reader // for the Sent mailbox; nil if the program keeps its own
	Message    io.Reader // for the recipients
	Sender     string
	Recipients []string
	// Draft says that it was written here. It is then sent only once, and the
	// draft with its Message-ID goes away.
	Draft bool
}

// Delivery is a message on its way to one or more recipients in one domain.
type Delivery struct {
	ID         string // of the submission
	Blob       string
	Sender     string
	Domain     string
	CreatedAt  time.Time
	Attempts   int // including the one that is due
	Recipients []Recipient
}

type Recipient struct {
	ID      int64
	Address string
}

// Submit saves a message in Sent and queues it, both or neither.
func (a *Account) Submit(ctx context.Context, s Submission) error {
	var sent *staged
	if s.Copy != nil {
		var err error
		if sent, err = a.stage(s.Copy); err != nil {
			return err
		}
		defer sent.discard()
	}
	out, err := a.stage(s.Message)
	if err != nil {
		return err
	}
	defer out.discard()
	now := time.Now()
	var blobs []string
	err = a.update(ctx, func(tx *sql.Tx) error {
		if s.Draft {
			// A second click on "Send" must not send twice.
			if err := checkUnsent(ctx, tx, sent.info.messageID); err != nil {
				return err
			}
			if blobs, err = destroyDrafts(ctx, tx, sent.info.messageID); err != nil {
				return err
			}
		}
		if sent != nil {
			mailbox, err := mailboxWithRole(ctx, tx, Sent)
			if err != nil {
				return err
			}
			id, _, err := a.insert(ctx, tx, sent, mailbox, []string{`\Seen`}, now)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE message SET submitted_at = ? WHERE id = ?`, now.Unix(), id); err != nil {
				return err
			}
		}
		if err := out.keep(); err != nil {
			return err
		}
		for _, r := range s.Recipients {
			domain := strings.ToLower(r[strings.LastIndexByte(r, '@')+1:])
			if _, err := tx.ExecContext(ctx, `INSERT INTO outgoing (submission, blob, sender, recipient, domain, created_at, next_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, s.ID, out.blob, s.Sender, r, domain, now.Unix(), now.Unix()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return a.dropBlobs(ctx, blobs)
}

// Outgoing is a recipient that still has to get a message.
type Outgoing struct {
	ID                int64
	Sender, Recipient string
	CreatedAt, NextAt time.Time
	Attempts          int
	Error             string // of the last attempt
	Trying            bool   // an attempt is going on
}

// Outgoing lists what waits in the queue.
func (a *Account) Outgoing(ctx context.Context) ([]Outgoing, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT id, sender, recipient, created_at, next_at, attempts, error, trying FROM outgoing ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []Outgoing
	for rows.Next() {
		var o Outgoing
		var created, next int64
		if err := rows.Scan(&o.ID, &o.Sender, &o.Recipient, &created, &next, &o.Attempts, &o.Error, &o.Trying); err != nil {
			return nil, err
		}
		o.CreatedAt, o.NextAt = time.Unix(created, 0), time.Unix(next, 0)
		list = append(list, o)
	}
	return list, rows.Err()
}

// NextDelivery returns when something is due, or ok = false if nothing waits.
func (a *Account) NextDelivery(ctx context.Context) (at time.Time, ok bool, err error) {
	var next sql.NullInt64
	err = a.db.QueryRowContext(ctx, `SELECT min(next_at) FROM outgoing`).Scan(&next)
	return time.Unix(next.Int64, 0), next.Valid, err
}

// ClaimDeliveries returns what is due, and puts it off by lease. So nothing is
// tried twice at once, and what a crash interrupts is tried again later.
func (a *Account) ClaimDeliveries(ctx context.Context, now time.Time, lease time.Duration) ([]Delivery, error) {
	var list []Delivery
	err := a.update(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `UPDATE outgoing SET attempts = attempts + 1, next_at = ?, trying = 1 WHERE next_at <= ?
			RETURNING id, submission, blob, sender, recipient, domain, created_at, attempts`, now.Add(lease).Unix(), now.Unix())
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		index := map[[2]string]int{} // by submission and domain
		for rows.Next() {
			var r Recipient
			var d Delivery
			var submission string
			var created int64
			if err := rows.Scan(&r.ID, &submission, &d.Blob, &d.Sender, &r.Address, &d.Domain, &created, &d.Attempts); err != nil {
				return err
			}
			key := [2]string{submission, d.Domain}
			i, ok := index[key]
			if !ok {
				d.ID, d.CreatedAt = submission, time.Unix(created, 0)
				i = len(list)
				index[key] = i
				list = append(list, d)
			}
			list[i].Recipients = append(list[i].Recipients, r)
			list[i].Attempts = max(list[i].Attempts, d.Attempts)
		}
		return rows.Err()
	})
	return list, err
}

// RetryDelivery sets when to try some recipients of a delivery again, after an
// attempt that failed for the given reason.
func (a *Account) RetryDelivery(ctx context.Context, recipients []int64, at time.Time, reason string) error {
	return a.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE outgoing SET next_at = ?, error = ?, trying = 0 WHERE id IN (SELECT value FROM json_each(?))`, at.Unix(), reason, encodeIDs(recipients))
		return err
	})
}

// RetryNow makes a waiting recipient due. It returns false if there is nothing
// to do: the message is gone, or on its way at this moment.
func (a *Account) RetryNow(ctx context.Context, recipient int64) (ok bool, err error) {
	err = a.update(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE outgoing SET next_at = unixepoch() WHERE id = ? AND trying = 0`, recipient)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		ok = n > 0
		return err
	})
	return ok, err
}

// CancelDelivery gives up on a waiting recipient without telling the sender. It
// returns false in the same cases as RetryNow.
func (a *Account) CancelDelivery(ctx context.Context, recipient int64) (ok bool, err error) {
	var blob string
	err = a.update(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `DELETE FROM outgoing WHERE id = ? AND trying = 0 RETURNING blob`, recipient).Scan(&blob)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, a.dropBlobs(ctx, []string{blob})
}

// Usage counts all messages of the account and their size.
func (a *Account) Usage(ctx context.Context) (s Status, err error) {
	err = a.db.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(size), 0) FROM message`).Scan(&s.Messages, &s.Size)
	return s, err
}

// FinishDelivery forgets some recipients of a delivery.
func (a *Account) FinishDelivery(ctx context.Context, d Delivery, recipients []int64) error {
	err := a.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM outgoing WHERE id IN (SELECT value FROM json_each(?))`, encodeIDs(recipients))
		return err
	})
	if err != nil {
		return err
	}
	return a.dropBlobs(ctx, []string{d.Blob})
}

// AccountIDs returns every account, for work that has to visit them all.
func (s *Store) AccountIDs(ctx context.Context) ([]int64, error) {
	return queryIDs(ctx, s.control, `SELECT id FROM account ORDER BY id`)
}

// Serves tells whether mail for a domain belongs here.
func (s *Store) Serves(ctx context.Context, domain string) (bool, error) {
	list, err := s.Domains(ctx)
	return slices.Contains(list, domain), err
}

// STSPolicy is another domain's MTA-STS policy, as it was fetched.
type STSPolicy struct {
	ID        string
	Text      string
	ExpiresAt time.Time
}

// STSPolicy returns the stored policy of a domain, or nil if there is none that
// is still valid.
func (s *Store) STSPolicy(ctx context.Context, domain string) (*STSPolicy, error) {
	var p STSPolicy
	var expires int64
	err := s.control.QueryRowContext(ctx, `SELECT id, policy, expires_at FROM mta_sts WHERE domain = ? AND expires_at > unixepoch()`, domain).Scan(&p.ID, &p.Text, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	p.ExpiresAt = time.Unix(expires, 0)
	return &p, nil
}

func (s *Store) SaveSTSPolicy(ctx context.Context, domain string, p STSPolicy) error {
	_, err := s.control.ExecContext(ctx, `INSERT INTO mta_sts (domain, id, policy, expires_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (domain) DO UPDATE SET id = excluded.id, policy = excluded.policy, expires_at = excluded.expires_at`,
		domain, p.ID, p.Text, p.ExpiresAt.Unix())
	return err
}
