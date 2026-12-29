// Command imap serves go-imap/v2's in-memory backend, so imaptest can exercise
// the library's protocol code. It is a throwaway M0 spike.
package main

import (
	"flag"
	"log"
	"net"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

func main() {
	listen := flag.String("listen", "localhost:1143", "listening address")
	flag.Parse()
	if err := run(*listen); err != nil {
		log.Fatal(err)
	}
}

func run(listen string) error {
	backend := imapmemserver.New()
	// imaptest logs in as two users to check that they do not see each other.
	for _, name := range []string{"user1", "user2"} {
		user := imapmemserver.NewUser(name, "pass")
		if err := user.Create("INBOX", nil); err != nil {
			return err
		}
		backend.AddUser(user)
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	log.Printf("listening on %s", ln.Addr())
	return imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return backend.NewSession(), nil, nil
		},
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapIMAP4rev2: {}},
		InsecureAuth: true, // plain text on localhost, for the test only
	}).Serve(ln)
}
