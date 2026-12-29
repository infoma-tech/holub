package store

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/infoma-tech/interceptor/internal/address"
)

// DKIMKey signs a domain's outgoing mail.
type DKIMKey struct {
	Selector string
	Private  crypto.Signer // *rsa.PrivateKey or ed25519.PrivateKey
}

// AddDomain starts serving a domain and creates its DKIM keys: Ed25519, and RSA
// for the receivers that do not know Ed25519 yet.
func (s *Store) AddDomain(ctx context.Context, name string) error {
	domain, err := address.ParseDomain(name)
	if err != nil {
		return err
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	err = inTx(ctx, s.control, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO domain (name) VALUES (?)`, domain); err != nil {
			return err
		}
		for _, k := range []DKIMKey{{"rsa1", rsaKey}, {"ed1", edKey}} {
			der, err := x509.MarshalPKCS8PrivateKey(k.Private)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO dkim_key (domain, selector, private_key) VALUES (?, ?, ?)`,
				domain, k.Selector, der); err != nil {
				return err
			}
		}
		return nil
	})
	return describe(err, domain)
}

func (s *Store) Domains(ctx context.Context) ([]string, error) {
	return queryStrings(ctx, s.control, `SELECT name FROM domain ORDER BY name`)
}

// DKIMKeys returns the keys of a domain, or ErrNoDomain.
func (s *Store) DKIMKeys(ctx context.Context, name string) ([]DKIMKey, error) {
	domain, err := address.ParseDomain(name)
	if err != nil {
		return nil, err
	}
	if err := s.checkDomain(ctx, domain); err != nil {
		return nil, err
	}
	rows, err := s.control.QueryContext(ctx, `SELECT selector, private_key FROM dkim_key WHERE domain = ? ORDER BY selector`, domain)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var keys []DKIMKey
	for rows.Next() {
		var k DKIMKey
		var der []byte
		if err := rows.Scan(&k.Selector, &der); err != nil {
			return nil, err
		}
		private, err := x509.ParsePKCS8PrivateKey(der)
		if err != nil {
			return nil, fmt.Errorf("dkim key %s of %s: %w", k.Selector, domain, err)
		}
		signer, ok := private.(crypto.Signer)
		if !ok {
			return nil, fmt.Errorf("dkim key %s of %s: %T cannot sign", k.Selector, domain, private)
		}
		k.Private = signer
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// AddAccount creates an account with its main address and default mailboxes.
func (s *Store) AddAccount(ctx context.Context, addr string) error {
	local, domain, err := parseAddress(addr)
	if err != nil {
		return err
	}
	if err := s.checkDomain(ctx, domain); err != nil {
		return err
	}
	err = inTx(ctx, s.control, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO account DEFAULT VALUES`)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO address (localpart, domain, account, is_alias) VALUES (?, ?, ?, 0)`,
			local, domain, id); err != nil {
			return err
		}
		// Before the commit, so that every account in control.db has its files.
		a, err := openAccount(ctx, s.accountDir(id), true)
		if err != nil {
			return err
		}
		return a.db.Close()
	})
	return describe(err, addr)
}

// AddAlias makes mail for alias go to the account that has the address to.
func (s *Store) AddAlias(ctx context.Context, alias, to string) error {
	local, domain, err := parseAddress(alias)
	if err != nil {
		return err
	}
	if err := s.checkDomain(ctx, domain); err != nil {
		return err
	}
	toLocal, toDomain, err := parseAddress(to)
	if err != nil {
		return err
	}
	res, err := s.control.ExecContext(ctx, `INSERT INTO address (localpart, domain, account, is_alias)
		SELECT ?, ?, account, 1 FROM address WHERE localpart = ? AND domain = ?`, local, domain, toLocal, toDomain)
	if err != nil {
		return describe(err, alias)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%s: %w", to, ErrNoAddress)
	}
	return nil
}

// RemoveAlias stops accepting mail for an alias. Main addresses stay.
func (s *Store) RemoveAlias(ctx context.Context, alias string) error {
	local, domain, err := parseAddress(alias)
	if err != nil {
		return err
	}
	res, err := s.control.ExecContext(ctx, `DELETE FROM address WHERE localpart = ? AND domain = ? AND is_alias = 1`, local, domain)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%s: no such alias: %w", alias, ErrNoAddress)
	}
	return nil
}

// Accounts returns the main address of every account.
func (s *Store) Accounts(ctx context.Context) ([]string, error) {
	return queryStrings(ctx, s.control, `SELECT localpart || '@' || domain FROM address WHERE is_alias = 0 ORDER BY domain, localpart`)
}

// Aliases returns lines of the form "alias -> main address".
func (s *Store) Aliases(ctx context.Context) ([]string, error) {
	return queryStrings(ctx, s.control, `SELECT a.localpart || '@' || a.domain || ' -> ' || m.localpart || '@' || m.domain
		FROM address a JOIN address m ON m.account = a.account AND m.is_alias = 0
		WHERE a.is_alias = 1 ORDER BY a.domain, a.localpart`)
}

// Lookup returns the account that receives mail for an address, or ErrNoDomain
// or ErrNoAddress. "ann+anything" reaches "ann". RFC 5321 requires every domain
// to accept mail for postmaster, so without such an address it goes to the
// domain's oldest account.
func (s *Store) Lookup(ctx context.Context, addr string) (int64, error) {
	local, domain, err := parseAddress(addr)
	if err != nil {
		return 0, err
	}
	if err := s.checkDomain(ctx, domain); err != nil {
		return 0, err
	}
	base, _, _ := strings.Cut(local, "+")
	var id int64
	err = s.control.QueryRowContext(ctx, `SELECT account FROM address WHERE domain = ? AND localpart IN (?, ?)
		ORDER BY localpart = ? DESC LIMIT 1`, domain, local, base, local).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) && base == "postmaster" {
		err = s.control.QueryRowContext(ctx, `SELECT account FROM address WHERE domain = ? ORDER BY account LIMIT 1`, domain).Scan(&id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%s: %w", addr, ErrNoAddress)
	}
	return id, err
}

func (s *Store) checkDomain(ctx context.Context, domain string) error {
	var n int
	if err := s.control.QueryRowContext(ctx, `SELECT count(*) FROM domain WHERE name = ?`, domain).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%s: %w", domain, ErrNoDomain)
	}
	return nil
}

// parseAddress splits an address into the form it is stored in, all lower case.
func parseAddress(s string) (local, domain string, err error) {
	a, err := address.Parse(s)
	if err != nil {
		return "", "", err
	}
	return strings.ToLower(a.Local), a.Domain, nil
}

// describe turns a unique constraint failure into ErrExists.
func describe(err error, what string) error {
	var e *sqlite.Error
	if errors.As(err, &e) && (e.Code() == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY || e.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE) {
		return fmt.Errorf("%s: %w", what, ErrExists)
	}
	return err
}

func queryStrings(ctx context.Context, db *sql.DB, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var list []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		list = append(list, s)
	}
	return list, rows.Err()
}
