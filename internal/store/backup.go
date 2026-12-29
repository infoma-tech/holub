package store

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"
	"time"
)

// A backup is a tar file with the layout of the data directory. Its last entry
// is control.db, so a backup that was cut off is easy to tell.

// restoredDir holds a restored backup until the server starts and takes it.
const restoredDir = "restored"

var backupPath = regexp.MustCompile(`^(control\.db|accounts/[0-9]+/(mail\.db|blobs/([0-9a-f]{2})/([0-9a-f]{64})))$`)

// Backup writes everything in the store, also while a server uses it.
func (s *Store) Backup(ctx context.Context, w io.Writer) error {
	if err := os.MkdirAll(filepath.Join(s.dir, "tmp"), 0o700); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(filepath.Join(s.dir, "tmp"), "backup-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(temp) }()

	// The list of accounts comes first, so every account in it has its files.
	control := filepath.Join(temp, "control.db")
	if err := snapshot(ctx, s.control, control); err != nil {
		return err
	}
	ids, err := s.AccountIDs(ctx)
	if err != nil {
		return err
	}
	out := tar.NewWriter(w)
	for _, id := range ids {
		if err := s.backupAccount(ctx, out, id, filepath.Join(temp, "mail.db")); err != nil {
			return fmt.Errorf("account %d: %w", id, err)
		}
	}
	if err := addFile(out, "control.db", control); err != nil {
		return err
	}
	return out.Close()
}

func (s *Store) backupAccount(ctx context.Context, out *tar.Writer, id int64, temp string) error {
	a, release, err := s.Account(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	dir := path.Join("accounts", strconv.FormatInt(id, 10))
	done := map[string]bool{}
	// A message that is destroyed after the snapshot takes its blob along. The
	// next snapshot does not have it any more.
	for range 20 {
		if err := os.Remove(temp); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := snapshot(ctx, a.db, temp); err != nil {
			return err
		}
		blobs, err := blobsOf(ctx, temp)
		if err != nil {
			return err
		}
		complete := true
		for _, blob := range blobs {
			if done[blob] {
				continue
			}
			err := addFile(out, path.Join(dir, "blobs", blob[:2], blob), a.blobPath(blob))
			if errors.Is(err, fs.ErrNotExist) {
				complete = false
				continue
			} else if err != nil {
				return err
			}
			done[blob] = true
		}
		if complete {
			return addFile(out, path.Join(dir, "mail.db"), temp)
		}
	}
	return errors.New("some raw messages are missing")
}

func snapshot(ctx context.Context, db *sql.DB, file string) error {
	_, err := db.ExecContext(ctx, `VACUUM INTO ?`, file)
	return err
}

// blobsOf lists the raw messages that an account's database needs.
func blobsOf(ctx context.Context, file string) ([]string, error) {
	db, err := openDB(ctx, file, "account", false)
	if err != nil {
		return nil, err
	}
	blobs, err := queryStrings(ctx, db, `SELECT blob FROM message UNION SELECT blob FROM outgoing`)
	return blobs, errors.Join(err, db.Close())
}

func addFile(out *tar.Writer, name, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if err := out.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: info.Size(), ModTime: info.ModTime()}); err != nil {
		return err
	}
	_, err = io.Copy(out, f)
	return err
}

// Restore unpacks and checks a backup, for an installation that has no domains
// and accounts yet. The next start of the server takes it, see TakeRestored.
func (s *Store) Restore(ctx context.Context, r io.Reader) error {
	if err := checkEmpty(ctx, s.control); err != nil {
		return err
	}
	temp := filepath.Join(s.dir, restoredDir+".tmp")
	if err := os.RemoveAll(temp); err != nil {
		return err
	}
	if err := os.Mkdir(temp, 0o700); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(temp) }()
	if err := unpack(temp, r); err != nil {
		return err
	}
	if err := verify(ctx, temp); err != nil {
		return err
	}
	syscall.Sync() // once for all files is much faster than one by one
	final := filepath.Join(s.dir, restoredDir)
	if err := os.RemoveAll(final); err != nil {
		return err
	}
	if err := os.Rename(temp, final); err != nil {
		return err
	}
	return syncDir(s.dir)
}

func checkEmpty(ctx context.Context, control *sql.DB) error {
	var used bool
	err := control.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM domain) OR EXISTS (SELECT 1 FROM account)`).Scan(&used)
	if err == nil && used {
		err = errors.New("a backup can only be restored to an installation without domains and accounts")
	}
	return err
}

func unpack(dir string, r io.Reader) error {
	in := tar.NewReader(r)
	last := ""
	for {
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return fmt.Errorf("read backup: %w", err)
		}
		parts := backupPath.FindStringSubmatch(h.Name)
		if parts == nil || h.Typeflag != tar.TypeReg {
			return fmt.Errorf("%q does not belong in a backup", h.Name)
		}
		last = h.Name
		file := filepath.Join(dir, filepath.FromSlash(h.Name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		sum := sha256.New()
		_, err = io.Copy(io.MultiWriter(f, sum), in)
		if err := errors.Join(err, f.Close()); err != nil {
			return fmt.Errorf("unpack %s: %w", h.Name, err)
		}
		if blob := parts[4]; blob != "" && blob != hex.EncodeToString(sum.Sum(nil)) {
			return fmt.Errorf("%s is damaged", h.Name)
		}
	}
	if last != "control.db" {
		return errors.New("the backup is not complete")
	}
	return nil
}

// verify checks that every account has a sound database and all its messages.
func verify(ctx context.Context, dir string) error {
	control, err := openDB(ctx, filepath.Join(dir, "control.db"), "control", false)
	if err != nil {
		return err
	}
	ids, err := queryIDs(ctx, control, `SELECT id FROM account`)
	if err := errors.Join(err, control.Close()); err != nil {
		return err
	}
	s := &Store{dir: dir}
	for _, id := range ids {
		blobs, err := blobsOf(ctx, filepath.Join(s.accountDir(id), "mail.db"))
		if err != nil {
			return fmt.Errorf("account %d: %w", id, err)
		}
		a := Account{dir: s.accountDir(id)}
		// An account without mail has none in the backup.
		if err := os.MkdirAll(filepath.Join(a.dir, "blobs"), 0o700); err != nil {
			return err
		}
		needed := map[string]bool{}
		for _, blob := range blobs {
			needed[blob] = true
			if _, err := os.Stat(a.blobPath(blob)); err != nil {
				return fmt.Errorf("account %d: a message is missing: %w", id, err)
			}
		}
		// Messages that were destroyed during the backup.
		files, err := filepath.Glob(filepath.Join(a.dir, "blobs", "*", "*"))
		if err != nil {
			return err
		}
		for _, f := range files {
			if !needed[filepath.Base(f)] {
				if err := os.Remove(f); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// TakeRestored puts a restored backup in place, if there is one. No other
// process may use the directory. It can be interrupted and called again.
func TakeRestored(ctx context.Context, dir string) error {
	restored := filepath.Join(dir, restoredDir)
	if _, err := os.Stat(restored); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	control := filepath.Join(dir, "control.db")
	if _, err := os.Stat(filepath.Join(restored, "control.db")); err == nil {
		if _, err := os.Stat(control); err == nil {
			db, err := openDB(ctx, control, "control", false)
			if err != nil {
				return err
			}
			if err := errors.Join(checkEmpty(ctx, db), db.Close()); err != nil {
				return fmt.Errorf("%s: %w", restored, err)
			}
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if err := os.Remove(control + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
		}
		accounts := filepath.Join(restored, "accounts")
		if _, err := os.Stat(accounts); err == nil {
			if err := os.RemoveAll(filepath.Join(dir, "accounts")); err != nil {
				return err
			}
			if err := os.Rename(accounts, filepath.Join(dir, "accounts")); err != nil {
				return err
			}
		}
		// Last, because without it the accounts do not count.
		if err := os.Rename(filepath.Join(restored, "control.db"), control); err != nil {
			return err
		}
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return os.RemoveAll(restored)
}

// Has tells whether the account has a message with this Message-ID and size.
func (a *Account) Has(ctx context.Context, messageID string, size int64) (found bool, err error) {
	err = a.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM message WHERE message_id = ? AND message_id != '' AND size = ?)`, messageID, size).Scan(&found)
	return found, err
}

// Import stores a message from another server in the mailbox at path, which it
// creates if needed. A message that the account already has, in any mailbox, is
// not added again.
func (a *Account) Import(ctx context.Context, path string, raw io.Reader, flags []string, receivedAt time.Time) (added bool, err error) {
	m, err := a.stage(raw)
	if err != nil {
		return false, err
	}
	defer m.discard()
	err = a.update(ctx, func(tx *sql.Tx) error {
		var known bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM message WHERE blob = ?)`, m.blob).Scan(&known); err != nil || known {
			return err
		}
		mailbox, err := makePath(ctx, tx, path)
		if err != nil {
			return err
		}
		added = true
		_, _, err = a.insert(ctx, tx, m, mailbox, MergeFlags(nil, AddFlags, flags), receivedAt)
		return err
	})
	return added && err == nil, err
}
