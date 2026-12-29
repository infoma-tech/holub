package main

import (
	"context"
	"fmt"
	"io"

	"github.com/infoma-tech/holub/internal/store"
)

// admin edits the control database directly. A running server reads it for
// every message, so changes apply at once.
func admin(ctx context.Context, w io.Writer, st *store.Store, args []string) error {
	if len(args) < 2 {
		return errUsage
	}
	command, rest := args[0]+" "+args[1], args[2:]
	switch {
	case command == "domain add" && len(rest) == 1:
		return st.AddDomain(ctx, rest[0])
	case command == "domain list" && len(rest) == 0:
		return list(ctx, w, st.Domains)
	case command == "account add" && len(rest) == 1:
		return st.AddAccount(ctx, rest[0])
	case command == "account list" && len(rest) == 0:
		return list(ctx, w, st.Accounts)
	case command == "account password" && len(rest) == 1:
		password, err := st.ResetWebPassword(ctx, rest[0])
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, password)
		return err
	case (command == "account grant" || command == "account revoke") && len(rest) == 1:
		return st.SetAdmin(ctx, rest[0], command == "account grant")
	case command == "alias add" && len(rest) == 2:
		return st.AddAlias(ctx, rest[0], rest[1])
	case command == "alias remove" && len(rest) == 1:
		return st.RemoveAlias(ctx, rest[0])
	case command == "alias list" && len(rest) == 0:
		return list(ctx, w, st.Aliases)
	case command == "password add" && len(rest) == 2:
		password, err := st.AddPassword(ctx, rest[0], rest[1])
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, password)
		return err
	case command == "password remove" && len(rest) == 2:
		return st.RemovePassword(ctx, rest[0], rest[1])
	case command == "password list" && len(rest) == 1:
		return list(ctx, w, func(ctx context.Context) ([]string, error) { return st.Passwords(ctx, rest[0]) })
	}
	return errUsage
}

func list(ctx context.Context, w io.Writer, get func(context.Context) ([]string, error)) error {
	lines, err := get(ctx)
	if err != nil {
		return err
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}
