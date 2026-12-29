package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"net/url"
	"path"

	_ "modernc.org/sqlite" // the "sqlite" driver
)

//go:embed migrations
var migrations embed.FS

// openDB opens the database at file and brings its schema up to date. It
// creates a missing file only when asked to: an account whose database is gone
// must fail loudly, not come back empty.
func openDB(ctx context.Context, file, schema string, create bool) (*sql.DB, error) {
	mode := "rw"
	if create {
		mode = "rwc"
	}
	dsn := url.URL{Scheme: "file", Path: file, RawQuery: url.Values{
		"mode":    {mode},
		"_txlock": {"immediate"},
		"_pragma": {
			"busy_timeout(10000)",
			"journal_mode(WAL)",
			"synchronous(FULL)",
			"foreign_keys(1)",
			"cache_size(-128)", // KiB; there is one cache per open account
		},
	}.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(1)
	if err := migrate(ctx, db, schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open %s: %w", file, err)
	}
	return db, nil
}

// migrate applies the embedded files of a schema that the database has not
// seen. PRAGMA user_version counts the applied ones.
func migrate(ctx context.Context, db *sql.DB, schema string) error {
	dir := path.Join("migrations", schema)
	files, err := fs.ReadDir(migrations, dir)
	if err != nil {
		return err
	}
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version == len(files) {
		return nil
	}
	return inTx(ctx, db, func(tx *sql.Tx) error {
		// Again, now that no other process can be migrating.
		if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
			return err
		}
		if version > len(files) {
			return fmt.Errorf("schema version %d is newer than this program (%d)", version, len(files))
		}
		for _, f := range files[version:] {
			script, err := fs.ReadFile(migrations, path.Join(dir, f.Name()))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, string(script)); err != nil {
				return fmt.Errorf("%s: %w", f.Name(), err)
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, len(files)))
		return err
	})
}

func inTx(ctx context.Context, db *sql.DB, do func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // does nothing after a commit
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}
