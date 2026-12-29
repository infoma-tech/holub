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
	Copy       io.Reader // for the Sent mailbox
	Message    io.Reader // for the recipients
	Sender     string
	Recipients []string
}

// Delivery is a message on its way to one or more recipients in one domain.
type Delivery struct {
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
	sent, err := a.stage(s.Copy)
	if err != nil {
		return err
	}
	defer sent.discard()
	out, err := a.stage(s.Message)
	if err != nil {
		return err
	}
	defer out.discard()
	now := time.Now()
	return a.update(ctx, func(tx *sql.Tx) error {
		mailbox, err := mailboxWithRole(ctx, tx, Sent)
		if err != nil {
			return err
		}
		uid, err := a.insert(ctx, tx, sent, mailbox, []string{`\Seen`}, now)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE message SET submitted_at = ? WHERE mailbox = ? AND uid = ?`, now.Unix(), mailbox, uid); err != nil {
			return err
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
		rows, err := tx.QueryContext(ctx, `UPDATE outgoing SET attempts = attempts + 1, next_at = ? WHERE next_at <= ?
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
				d.CreatedAt = time.Unix(created, 0)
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

// RetryDelivery sets when to try some recipients of a delivery again.
func (a *Account) RetryDelivery(ctx context.Context, recipients []int64, at time.Time) error {
	return a.update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE outgoing SET next_at = ? WHERE id IN (SELECT value FROM json_each(?))`, at.Unix(), encodeIDs(recipients))
		return err
	})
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
