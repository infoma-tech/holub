// Command imap serves the real IMAP server without TLS on a store of two new
// accounts, so that imaptest can run against it. The password is "pass".
package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"os"
	"path/filepath"

	"github.com/infoma-tech/interceptor/internal/imap"
	"github.com/infoma-tech/interceptor/internal/store"
)

func main() {
	listen := flag.String("listen", "localhost:1143", "listening address")
	flag.Parse()
	if err := run(*listen); err != nil {
		log.Fatal(err)
	}
}

func run(listen string) error {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "imap-spike-")
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, dir)
	if err != nil {
		return err
	}
	if err := st.AddDomain(ctx, "example.org"); err != nil {
		return err
	}
	// imaptest logs in as two users to check that they do not see each other.
	for _, name := range []string{"user1@example.org", "user2@example.org"} {
		if err := st.AddAccount(ctx, name); err != nil {
			return err
		}
		if _, err := st.AddPassword(ctx, name, "imaptest"); err != nil {
			return err
		}
	}
	// imaptest needs one password for both, which the store would never make.
	control, err := sql.Open("sqlite", filepath.Join(dir, "control.db"))
	if err != nil {
		return err
	}
	if _, err := control.ExecContext(ctx, `UPDATE app_password SET hash = ?`, fmt.Sprintf("%x", sha256.Sum256([]byte("pass")))); err != nil {
		return err
	}
	if err := control.Close(); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	fmt.Println("listening on", ln.Addr(), "with data in", dir)
	server := imap.Server{Store: st, Log: slog.New(slog.NewTextHandler(os.Stderr, nil)), InsecureAuth: true}
	return server.New().Serve(ln)
}
