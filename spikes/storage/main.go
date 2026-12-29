// Command storage measures how one process copes with one SQLite database per
// account. It is a throwaway M0 spike, not the server's store.
package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS message (
	uid INTEGER PRIMARY KEY, hash TEXT NOT NULL, sender TEXT NOT NULL,
	subject TEXT NOT NULL, size INTEGER NOT NULL, received INTEGER NOT NULL,
	modseq INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS change (modseq INTEGER PRIMARY KEY, uid INTEGER NOT NULL);
CREATE VIRTUAL TABLE IF NOT EXISTS search USING fts5(subject, sender, body, content='');
`

// cacheKiB is set once from the flags, before any database opens.
var cacheKiB int

var words = strings.Fields(`invoice meeting budget report project holiday
flight ticket review contract server backup release garden school music
рахунок зустріч бюджет звіт проєкт відпустка квиток договір сервер школа`)

func main() {
	var (
		dir      = flag.String("dir", "", "data directory (default: a temporary one)")
		accounts = flag.Int("accounts", 1000, "number of account databases")
		seed     = flag.Int("seed", 100, "messages per account before measuring")
		workers  = flag.Int("workers", 64, "concurrent deliveries")
		readers  = flag.Int("readers", 16, "concurrent searches")
		size     = flag.Int("size", 20_000, "message size in bytes")
		cache    = flag.Int("cache", 2000, "SQLite page cache per connection in KiB")
		duration = flag.Duration("duration", 10*time.Second, "length of each measurement")
	)
	flag.Parse()
	cacheKiB = *cache
	if err := run(*dir, *accounts, *seed, *workers, *readers, *size, *duration); err != nil {
		log.Fatal(err)
	}
}

func run(dir string, accounts, seed, workers, readers, size int, duration time.Duration) error {
	if dir == "" {
		tmp, err := os.MkdirTemp("", "storage-spike")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		dir = tmp
	}
	ctx := context.Background()

	stores := make([]*store, accounts)
	start := time.Now()
	err := parallel(accounts, workers, func(i int) (err error) {
		stores[i], err = open(filepath.Join(dir, fmt.Sprintf("%06d", i)))
		return err
	})
	if err != nil {
		return err
	}
	fmt.Printf("create %d databases: %v\n", accounts, time.Since(start).Round(time.Millisecond))
	defer func() {
		for _, s := range stores {
			s.db.Close()
		}
	}()

	start = time.Now()
	err = parallel(accounts, workers, func(i int) error { return stores[i].seed(ctx, seed, size) })
	if err != nil {
		return err
	}
	fmt.Printf("seed %d messages: %v\n", accounts*seed, time.Since(start).Round(time.Millisecond))
	usage("all databases open")

	deliver := func() error { return stores[rand.IntN(accounts)].deliver(ctx, message(size)) }
	search := func() error { return stores[rand.IntN(accounts)].search(ctx, words[rand.IntN(len(words))]) }
	one := func() error { return stores[0].deliver(ctx, message(size)) }

	for _, m := range []struct {
		name string
		load []load
	}{
		{"deliver to random accounts", []load{{"deliver", workers, deliver}}},
		{"deliver to a single account", []load{{"deliver", workers, one}}},
		{"search", []load{{"search", readers, search}}},
		{"deliver and search together", []load{{"deliver", workers, deliver}, {"search", readers, search}}},
	} {
		fmt.Printf("\n%s\n", m.name)
		if err := measure(duration, m.load); err != nil {
			return err
		}
	}
	usage("\nafter load")

	start = time.Now()
	err = parallel(accounts, workers, func(i int) error {
		if err := stores[i].db.Close(); err != nil {
			return err
		}
		var err error
		if stores[i], err = open(stores[i].dir); err != nil {
			return err
		}
		var n int
		return stores[i].db.QueryRowContext(ctx, `SELECT count(*) FROM message`).Scan(&n)
	})
	if err != nil {
		return err
	}
	fmt.Printf("close, reopen and query every database: %v\n", time.Since(start).Round(time.Millisecond))
	usage("reopened, idle")
	return nil
}

type store struct {
	dir string
	db  *sql.DB
	mu  sync.Mutex // one writer, so waiting happens here and not in SQLite's busy loop
}

func open(dir string) (*store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "mail.db")+
		"?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)&_txlock=immediate"+
		fmt.Sprintf("&_pragma=cache_size(-%d)", cacheKiB))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", dir, err)
	}
	return &store{dir: dir, db: db}, nil
}

// deliver makes a message durable the way the architecture describes: blob
// first, synced, then the rows that refer to it in one transaction.
func (s *store) deliver(ctx context.Context, body string) error {
	hash, err := s.writeBlob(body)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insert(ctx, tx, hash, body); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) seed(ctx context.Context, n, size int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for range n {
		if err := insert(ctx, tx, "", message(size)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func insert(ctx context.Context, tx *sql.Tx, hash, body string) error {
	subject := words[rand.IntN(len(words))] + " " + words[rand.IntN(len(words))]
	res, err := tx.ExecContext(ctx, `INSERT INTO message (hash, sender, subject, size, received, modseq)
		VALUES (?, 'ann@example.org', ?, ?, ?, (SELECT coalesce(max(modseq), 0) + 1 FROM change))`,
		hash, subject, len(body), time.Now().Unix())
	if err != nil {
		return err
	}
	uid, err := res.LastInsertId()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO change (uid) VALUES (?)`, uid); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO search (rowid, subject, sender, body) VALUES (?, ?, 'ann@example.org', ?)`,
		uid, subject, body)
	return err
}

func (s *store) writeBlob(body string) (string, error) {
	sum := sha256.Sum256([]byte(body))
	hash := hex.EncodeToString(sum[:])
	dir := filepath.Join(s.dir, "blobs", hash[:2])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "tmp-")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := f.WriteString(body); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, hash)); err != nil {
		return "", err
	}
	// Both directories: the entry for the blob and the one for its parent.
	if err := syncDir(dir); err != nil {
		return "", err
	}
	return hash, syncDir(filepath.Dir(dir))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (s *store) search(ctx context.Context, word string) error {
	rows, err := s.db.QueryContext(ctx, `SELECT m.uid, m.subject FROM search JOIN message m ON m.uid = search.rowid
		WHERE search MATCH ? ORDER BY m.uid DESC LIMIT 50`, word)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var uid int64
		var subject string
		if err := rows.Scan(&uid, &subject); err != nil {
			return err
		}
	}
	return rows.Err()
}

func message(size int) string {
	var b strings.Builder
	b.Grow(size + 32)
	fmt.Fprintf(&b, "%x ", rand.Uint64())
	for b.Len() < size {
		// Half vocabulary, half unique tokens, so the index grows as with real mail.
		b.WriteString(words[rand.IntN(len(words))])
		fmt.Fprintf(&b, " t%x ", rand.IntN(50_000))
	}
	return b.String()
}

type load struct {
	name    string
	workers int
	do      func() error
}

func measure(d time.Duration, loads []load) error {
	var wg sync.WaitGroup
	var failed atomic.Pointer[error]
	took := make([][]time.Duration, len(loads))
	start := time.Now()
	for i, l := range loads {
		var mu sync.Mutex
		for range l.workers {
			wg.Go(func() {
				var mine []time.Duration
				for time.Since(start) < d && failed.Load() == nil {
					t := time.Now()
					if err := l.do(); err != nil {
						failed.Store(&err)
						return
					}
					mine = append(mine, time.Since(t))
				}
				mu.Lock()
				took[i] = append(took[i], mine...)
				mu.Unlock()
			})
		}
	}
	wg.Wait()
	if err := failed.Load(); err != nil {
		return *err
	}
	elapsed := time.Since(start).Seconds()
	for i, l := range loads {
		t := took[i]
		if len(t) == 0 {
			return fmt.Errorf("%s: nothing finished", l.name)
		}
		slices.Sort(t)
		fmt.Printf("  %-8s %3d workers: %7.0f/s  p50 %v  p99 %v\n", l.name, l.workers, float64(len(t))/elapsed,
			t[len(t)/2].Round(10*time.Microsecond), t[len(t)*99/100].Round(10*time.Microsecond))
	}
	return nil
}

func usage(when string) {
	runtime.GC()
	rss := "unknown"
	if b, err := os.ReadFile("/proc/self/status"); err == nil {
		for line := range strings.Lines(string(b)) {
			if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
				rss = strings.TrimSpace(v)
			}
		}
	}
	files, _ := os.ReadDir("/proc/self/fd")
	fmt.Printf("%s: rss %s, %d open files\n", when, rss, len(files))
}

func parallel(n, workers int, do func(int) error) error {
	var next atomic.Int64
	var wg sync.WaitGroup
	var failed atomic.Pointer[error]
	for range workers {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < n && failed.Load() == nil; i = int(next.Add(1)) - 1 {
				if err := do(i); err != nil {
					failed.Store(&err)
				}
			}
		})
	}
	wg.Wait()
	if err := failed.Load(); err != nil {
		return *err
	}
	return nil
}
