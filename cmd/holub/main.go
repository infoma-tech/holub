// Command holub is a self-hosted mail server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/infoma-tech/holub/internal/config"
	"github.com/infoma-tech/holub/internal/store"
)

const usage = `usage: holub [-config file] <command>

  serve                          run the server
  dns <domain>                   print the DNS records to publish
  backup                         write a backup of everything to standard output
  restore                        read a backup from standard input, for an empty server
  import <address> <url>         copy the mail of an account elsewhere, for example
                                 from imaps://ann@old.example@imap.old.example

  admin domain add <domain>      serve a domain and create its DKIM keys
  admin domain list
  admin account add <address>    create an account
  admin account list
  admin account password <address>           set a new password for the web interface
  admin account grant <address>              let the owner administer the server
  admin account revoke <address>
  admin alias add <alias> <address>
  admin alias remove <alias>
  admin alias list
  admin password add <address> <device>      create a password for a mail program
  admin password remove <address> <device>
  admin password list <address>
`

var errUsage = errors.New("unknown command")

func main() {
	file := flag.String("config", "/etc/holub/holub.yaml", "configuration file")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx, *file, flag.Args())
	if errors.Is(err, errUsage) {
		flag.Usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "holub:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, file string, args []string) (err error) {
	if len(args) == 0 {
		return errUsage
	}
	c, err := config.Load(file)
	if err != nil {
		return err
	}
	if args[0] == "serve" {
		if err := store.TakeRestored(ctx, c.DataDir); err != nil {
			return err
		}
	}
	st, err := store.Open(ctx, c.DataDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, st.Close()) }()

	switch command, rest := args[0], args[1:]; {
	case command == "serve" && len(rest) == 0:
		return serve(ctx, c, st)
	case command == "dns" && len(rest) == 1:
		return printDNS(ctx, os.Stdout, c, st, rest[0])
	case command == "backup" && len(rest) == 0:
		return backup(ctx, st, os.Stdout)
	case command == "restore" && len(rest) == 0:
		return restore(ctx, st, os.Stdin)
	case command == "import" && len(rest) == 2:
		return importMail(ctx, os.Stdout, st, rest[0], rest[1])
	case command == "admin":
		return admin(ctx, os.Stdout, st, rest)
	}
	return errUsage
}
