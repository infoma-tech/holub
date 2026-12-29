package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrLogin says that the address or the password is wrong, but not which.
var ErrLogin = errors.New("wrong address or password")

// AddPassword creates a password for one device or program, and returns it.
// Only its hash is stored, so it cannot be shown again.
func (s *Store) AddPassword(ctx context.Context, addr, name string) (string, error) {
	account, err := s.accountOf(ctx, addr)
	if err != nil {
		return "", err
	}
	// 26 characters with 130 random bits, in groups for those who type it.
	text := strings.ToLower(rand.Text())
	password := text[:6] + "-" + text[6:12] + "-" + text[12:19] + "-" + text[19:]
	_, err = s.control.ExecContext(ctx, `INSERT INTO app_password (account, name, hash, created_at) VALUES (?, ?, ?, ?)`,
		account, name, hashPassword(password), time.Now().Unix())
	if err != nil {
		return "", describe(err, name)
	}
	return password, nil
}

func (s *Store) RemovePassword(ctx context.Context, addr, name string) error {
	account, err := s.accountOf(ctx, addr)
	if err != nil {
		return err
	}
	res, err := s.control.ExecContext(ctx, `DELETE FROM app_password WHERE account = ? AND name = ?`, account, name)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%s has no password %q", addr, name)
	}
	return nil
}

// Passwords returns the names of an account's passwords.
func (s *Store) Passwords(ctx context.Context, addr string) ([]string, error) {
	account, err := s.accountOf(ctx, addr)
	if err != nil {
		return nil, err
	}
	return queryStrings(ctx, s.control, `SELECT name FROM app_password WHERE account = ? ORDER BY name`, account)
}

// Login returns the account that has the address and the password, or ErrLogin.
func (s *Store) Login(ctx context.Context, addr, password string) (int64, error) {
	local, domain, err := parseAddress(addr)
	if err != nil {
		return 0, ErrLogin
	}
	var account int64
	err = s.control.QueryRowContext(ctx, `SELECT a.account FROM address a JOIN app_password p ON p.account = a.account
		WHERE a.localpart = ? AND a.domain = ? AND p.hash = ?`, local, domain, hashPassword(password)).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrLogin
	}
	return account, err
}

// accountOf returns the account that has exactly this address.
func (s *Store) accountOf(ctx context.Context, addr string) (int64, error) {
	local, domain, err := parseAddress(addr)
	if err != nil {
		return 0, err
	}
	var account int64
	err = s.control.QueryRowContext(ctx, `SELECT account FROM address WHERE localpart = ? AND domain = ?`, local, domain).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%s: %w", addr, ErrNoAddress)
	}
	return account, err
}

// hashPassword ignores what people add or change when they copy a password.
func hashPassword(password string) string {
	password = strings.NewReplacer("-", "", " ", "").Replace(strings.ToLower(password))
	sum := sha256.Sum256([]byte(password))
	return hex.EncodeToString(sum[:])
}
