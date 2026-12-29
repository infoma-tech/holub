package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/emersion/go-imap/v2/imapclient"
	"golang.org/x/term"

	"github.com/infoma-tech/holub/internal/imap"
	"github.com/infoma-tech/holub/internal/store"
)

func backup(ctx context.Context, st *store.Store, out *os.File) error {
	if term.IsTerminal(int(out.Fd())) {
		return errors.New("the backup goes to standard output, so send it to a file: holub backup > holub.tar")
	}
	return st.Backup(ctx, out)
}

func restore(ctx context.Context, st *store.Store, in io.Reader) error {
	if err := st.Restore(ctx, bufio.NewReaderSize(in, 1<<20)); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "The backup is complete and in place. Restart the server to use it.")
	return nil
}

// importMail copies mail from another server into the account of addr.
func importMail(ctx context.Context, w io.Writer, st *store.Store, addr, from string) error {
	id, err := st.Lookup(ctx, addr)
	if err != nil {
		return err
	}
	u, err := url.Parse(from)
	if err != nil || u.User == nil || u.Hostname() == "" {
		return errors.New("the address of the other server looks like imaps://user@host")
	}
	dial, port := imapclient.DialTLS, "993"
	switch u.Scheme {
	case "imaps":
	case "imap":
		dial, port = imapclient.DialStartTLS, "143" // never without TLS
	default:
		return fmt.Errorf("%q is not imaps or imap", u.Scheme)
	}
	if u.Port() != "" {
		port = u.Port()
	}
	// Not in the arguments, where other users of the machine could see it.
	password, err := readPassword("Password of " + u.User.Username() + ": ")
	if err != nil {
		return err
	}
	c, err := dial(net.JoinHostPort(u.Hostname(), port), nil)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if err := c.Login(u.User.Username(), password).Wait(); err != nil {
		return fmt.Errorf("log in: %w", err)
	}
	account, release, err := st.Account(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	if err := imap.Import(ctx, c, account, func(line string) { _, _ = fmt.Fprintln(w, line) }); err != nil {
		return err
	}
	return c.Logout().Wait()
}

func readPassword(prompt string) (string, error) {
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, prompt)
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		return string(b), err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if errors.Is(err, io.EOF) && line != "" {
		err = nil
	}
	return strings.TrimRight(line, "\r\n"), err
}
