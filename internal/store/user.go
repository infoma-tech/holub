package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// sessionTime is how long a web login lasts.
const sessionTime = 30 * 24 * time.Hour

// MinPassword is the least length of a web password.
const MinPassword = 10

var ErrShortPassword = errors.New("the password is too short")

// User is the owner of an account.
type User struct {
	ID        int64
	Address   string   // the main one
	Addresses []string // all, the main one first
	Name      string
	Language  string // empty: not chosen
	Admin     bool
}

// Users returns the owners of all accounts, by address.
func (s *Store) Users(ctx context.Context) ([]User, error) { return s.users(ctx, 0) }

// User returns the owner of an account.
func (s *Store) User(ctx context.Context, id int64) (User, error) {
	list, err := s.users(ctx, id)
	if err == nil && len(list) == 0 {
		err = ErrNoAddress
	}
	if err != nil {
		return User{}, err
	}
	return list[0], nil
}

func (s *Store) users(ctx context.Context, id int64) ([]User, error) {
	rows, err := s.control.QueryContext(ctx, `SELECT c.id, c.name, c.language, c.is_admin, a.localpart || '@' || a.domain
		FROM account c JOIN address m ON m.account = c.id AND m.is_alias = 0 JOIN address a ON a.account = c.id
		WHERE ? IN (0, c.id) ORDER BY m.domain, m.localpart, a.is_alias, a.domain, a.localpart`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Name, &u.Language, &u.Admin, &u.Address); err != nil {
			return nil, err
		}
		if len(list) == 0 || list[len(list)-1].ID != u.ID {
			list = append(list, u)
		}
		last := &list[len(list)-1]
		last.Addresses = append(last.Addresses, u.Address)
	}
	return list, rows.Err()
}

func (s *Store) SetProfile(ctx context.Context, id int64, name, language string) error {
	_, err := s.control.ExecContext(ctx, `UPDATE account SET name = ?, language = ? WHERE id = ?`, name, language, id)
	return err
}

func (s *Store) SetAdmin(ctx context.Context, addr string, admin bool) error {
	id, err := s.accountOf(ctx, addr)
	if err != nil {
		return err
	}
	_, err = s.control.ExecContext(ctx, `UPDATE account SET is_admin = ? WHERE id = ?`, admin, id)
	return err
}

// SetWebPassword changes the password for the web interface, and ends the
// account's sessions.
func (s *Store) SetWebPassword(ctx context.Context, id int64, password string) error {
	if len([]rune(password)) < MinPassword {
		return ErrShortPassword
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt) // never fails
	hash := hex.EncodeToString(salt) + ":" + hex.EncodeToString(slowHash(password, salt))
	return inTx(ctx, s.control, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE account SET password = ? WHERE id = ?`, hash, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM session WHERE account = ?`, id)
		return err
	})
}

// ResetWebPassword gives an account a random web password and returns it.
func (s *Store) ResetWebPassword(ctx context.Context, addr string) (string, error) {
	id, err := s.accountOf(ctx, addr)
	if err != nil {
		return "", err
	}
	text := strings.ToLower(rand.Text())
	password := text[:5] + "-" + text[5:10] + "-" + text[10:15] + "-" + text[15:20]
	return password, s.SetWebPassword(ctx, id, password)
}

// slowHash takes some 20 ms and 19 MiB, as OWASP advises.
func slowHash(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, 2, 19<<10, 1, 32)
}

// WebLogin returns the account that has the address and the web password, or
// ErrLogin. App passwords do not work here: one that leaks from a phone must
// not open the settings.
func (s *Store) WebLogin(ctx context.Context, addr, password string) (int64, error) {
	var id int64
	stored := ""
	local, domain, err := parseAddress(addr)
	if err == nil {
		err = s.control.QueryRowContext(ctx, `SELECT c.id, c.password FROM address a JOIN account c ON c.id = a.account
			WHERE a.localpart = ? AND a.domain = ?`, local, domain).Scan(&id, &stored)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	saltHex, hashHex, _ := strings.Cut(stored, ":")
	salt, _ := hex.DecodeString(saltHex)
	hash, _ := hex.DecodeString(hashHex)
	// Also without an account, so that the time does not tell who has one.
	if subtle.ConstantTimeCompare(slowHash(password, salt), hash) != 1 {
		return 0, ErrLogin
	}
	return id, nil
}

// NewSession logs an account in and returns the token for its cookie.
func (s *Store) NewSession(ctx context.Context, id int64) (token string, expires time.Time, err error) {
	token, expires = rand.Text(), time.Now().Add(sessionTime)
	err = inTx(ctx, s.control, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM session WHERE expires_at < unixepoch()`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO session (hash, account, expires_at) VALUES (?, ?, ?)`, hashToken(token), id, expires.Unix())
		return err
	})
	return token, expires, err
}

// Session returns the user that a token belongs to, or ErrLogin.
func (s *Store) Session(ctx context.Context, token string) (User, error) {
	var id int64
	err := s.control.QueryRowContext(ctx, `SELECT account FROM session WHERE hash = ? AND expires_at > unixepoch()`, hashToken(token)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrLogin
	} else if err != nil {
		return User{}, err
	}
	return s.User(ctx, id)
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Store) EndSession(ctx context.Context, token string) error {
	_, err := s.control.ExecContext(ctx, `DELETE FROM session WHERE hash = ?`, hashToken(token))
	if err != nil {
		return fmt.Errorf("end session: %w", err)
	}
	return nil
}
