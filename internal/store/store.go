// Package store is the only place mail lives. A control database holds
// domains, accounts and addresses; every account has a directory of its own
// with a database and its raw messages. No query spans two accounts.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

var (
	ErrNoDomain  = errors.New("domain is not served here")
	ErrNoAddress = errors.New("no such address")
	ErrExists    = errors.New("already exists")
)

// idleAfter is how long an unused account database stays open.
const idleAfter = 5 * time.Minute

type Store struct {
	dir     string
	control *sql.DB

	mu   sync.Mutex
	open map[int64]*entry
}

// entry is an account that is open or being opened.
type entry struct {
	ready   chan struct{} // closed once account and err are set
	account *Account
	err     error

	users int // guarded by Store.mu
	timer *time.Timer
}

func Open(ctx context.Context, dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	control, err := openDB(ctx, filepath.Join(dir, "control.db"), "control", true)
	if err != nil {
		return nil, err
	}
	return &Store{dir: dir, control: control, open: map[int64]*entry{}}, nil
}

// Close closes every database. Accounts must have been released.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	errs := []error{s.control.Close()}
	for id, e := range s.open {
		if e.timer != nil {
			e.timer.Stop()
		}
		if e.account != nil {
			errs = append(errs, e.account.db.Close())
		}
		delete(s.open, id)
	}
	return errors.Join(errs...)
}

func (s *Store) accountDir(id int64) string {
	return filepath.Join(s.dir, "accounts", strconv.FormatInt(id, 10))
}

// Account opens an account, or returns the already open one. The caller must
// call release when done with it.
func (s *Store) Account(ctx context.Context, id int64) (a *Account, release func(), err error) {
	s.mu.Lock()
	e := s.open[id]
	opening := e == nil
	if opening {
		e = &entry{ready: make(chan struct{})}
		s.open[id] = e
	}
	e.users++
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	s.mu.Unlock()

	if opening {
		// Others may be waiting for this, so one caller giving up must not fail it.
		e.account, e.err = openAccount(context.WithoutCancel(ctx), s.accountDir(id), false)
		close(e.ready)
	}
	<-e.ready
	if e.err != nil {
		s.mu.Lock()
		if s.open[id] == e {
			delete(s.open, id)
		}
		s.mu.Unlock()
		return nil, nil, fmt.Errorf("account %d: %w", id, e.err)
	}
	return e.account, sync.OnceFunc(func() { s.release(id, e) }), nil
}

func (s *Store) release(id int64, e *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.users--
	if e.users > 0 || s.open[id] != e {
		return
	}
	e.timer = time.AfterFunc(idleAfter, func() { s.closeIdle(id, e) })
}

func (s *Store) closeIdle(id int64, e *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.users > 0 || s.open[id] != e {
		return // taken again just as the timer fired
	}
	delete(s.open, id)
	_ = e.account.db.Close()
}
