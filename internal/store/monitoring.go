package store

import (
	"context"
	"database/sql"
	"time"
)

// HistoryTime is how long administrators can look back.
const HistoryTime = 30 * 24 * time.Hour

// Traffic is how often a kind of event happened in one hour.
type Traffic struct {
	Hour  time.Time
	Event string
	Count int64
}

// AddTraffic adds to the counts, and forgets those that are too old.
func (s *Store) AddTraffic(ctx context.Context, list []Traffic) error {
	if len(list) == 0 {
		return nil
	}
	return inTx(ctx, s.control, func(tx *sql.Tx) error {
		for _, t := range list {
			if _, err := tx.ExecContext(ctx, `INSERT INTO traffic (hour, event, count) VALUES (?, ?, ?)
				ON CONFLICT (hour, event) DO UPDATE SET count = count + excluded.count`, t.Hour.Unix(), t.Event, t.Count); err != nil {
				return err
			}
		}
		// A day more, because the first day of the history is a whole one.
		_, err := tx.ExecContext(ctx, `DELETE FROM traffic WHERE hour < ?`, time.Now().Add(-HistoryTime-24*time.Hour).Unix())
		return err
	})
}

// Traffic returns the counts since a time, oldest first.
func (s *Store) Traffic(ctx context.Context, since time.Time) ([]Traffic, error) {
	rows, err := s.control.QueryContext(ctx, `SELECT hour, event, count FROM traffic WHERE hour >= ? ORDER BY hour`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []Traffic
	for rows.Next() {
		var t Traffic
		var hour int64
		if err := rows.Scan(&hour, &t.Event, &t.Count); err != nil {
			return nil, err
		}
		t.Hour = time.Unix(hour, 0)
		list = append(list, t)
	}
	return list, rows.Err()
}

// Bounce is a recipient who did not get a message.
type Bounce struct {
	At                        time.Time
	Sender, Recipient, Reason string
}

func (s *Store) AddBounce(ctx context.Context, b Bounce) error {
	return inTx(ctx, s.control, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO bounce (at, sender, recipient, reason) VALUES (?, ?, ?, ?)`,
			b.At.Unix(), b.Sender, b.Recipient, b.Reason); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM bounce WHERE at < ?`, b.At.Add(-HistoryTime).Unix())
		return err
	})
}

// Bounces returns the newest ones first, and not more than limit.
func (s *Store) Bounces(ctx context.Context, since time.Time, limit int) ([]Bounce, error) {
	rows, err := s.control.QueryContext(ctx, `SELECT at, sender, recipient, reason FROM bounce WHERE at >= ? ORDER BY id DESC LIMIT ?`, since.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []Bounce
	for rows.Next() {
		var b Bounce
		var at int64
		if err := rows.Scan(&at, &b.Sender, &b.Recipient, &b.Reason); err != nil {
			return nil, err
		}
		b.At = time.Unix(at, 0)
		list = append(list, b)
	}
	return list, rows.Err()
}
