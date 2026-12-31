// Package imap lets mail clients read the store over IMAP4rev1 and rev2.
package imap

import (
	"context"
	"crypto/tls"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"

	"github.com/infoma-tech/holub/internal/metrics"
	"github.com/infoma-tech/holub/internal/store"
)

// Server serves mail clients. Its listener must speak TLS already: there is no
// STARTTLS, which RFC 8314 advises against.
type Server struct {
	Store   *store.Store
	Log     *slog.Logger
	Metrics *metrics.Metrics
	// InsecureAuth allows logins without TLS, for tests.
	InsecureAuth bool
}

// maxAppend is the size limit of an uploaded message.
const maxAppend = 50 << 20

const handshakeTime = 30 * time.Second

func (s *Server) New() *imapserver.Server {
	return imapserver.New(&imapserver.Options{
		NewSession: func(c *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			remote, _, _ := net.SplitHostPort(c.NetConn().RemoteAddr().String())
			log := s.Log.With("remote", remote)
			if err := handshake(c.NetConn(), log); err != nil {
				return nil, nil, err
			}
			return &session{server: s, conn: c, log: log}, nil, nil
		},
		// No BINARY: the library leaves the offset out of partial answers.
		Caps: imap.CapSet{
			imap.CapIMAP4rev1:    {},
			imap.CapIMAP4rev2:    {},
			imap.CapNamespace:    {},
			imap.CapUIDPlus:      {},
			imap.CapESearch:      {},
			imap.CapSearchRes:    {},
			imap.CapListExtended: {},
			imap.CapListStatus:   {},
			imap.CapMove:         {},
			imap.CapStatusSize:   {},
			imap.CapChildren:     {},
			imap.CapSpecialUse:   {},
			imap.CapLiteralPlus:  {},
		},
		Logger:       slog.NewLogLogger(s.Log.Handler(), slog.LevelInfo),
		InsecureAuth: s.InsecureAuth,
	})
}

// handshake starts TLS now, because the library's message about a failure does
// not say who called. Most often that is a mail program set to STARTTLS.
func handshake(conn net.Conn, log *slog.Logger) error {
	secure, ok := conn.(*tls.Conn)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(background, handshakeTime)
	defer cancel()
	if err := secure.HandshakeContext(ctx); err != nil {
		log.Info("imap tls handshake failed", "err", err)
		return &imap.Error{Type: imap.StatusResponseTypeBye, Text: "This port needs TLS"}
	}
	return nil
}

// failure turns errors of the store into IMAP responses. Others stay as they
// are: the library logs them and reports a server bug.
func failure(err error) error {
	code := imap.ResponseCode("")
	switch {
	case errors.Is(err, store.ErrNoMailbox):
		code = imap.ResponseCodeNonExistent
	case errors.Is(err, store.ErrExists):
		code = imap.ResponseCodeAlreadyExists
	case errors.Is(err, store.ErrHasChildren):
		code = imap.ResponseCodeHasChildren
	case errors.Is(err, store.ErrProtected), errors.Is(err, store.ErrBadName):
		code = imap.ResponseCodeCannot
	case errors.Is(err, fs.ErrNotExist):
		code = "EXPUNGEISSUED"
	default:
		return err
	}
	return no(code, err.Error())
}

// missingTarget is failure for commands that put messages into a mailbox. The
// code tells the client to create it.
func missingTarget(err error) error {
	if errors.Is(err, store.ErrNoMailbox) {
		return no(imap.ResponseCodeTryCreate, err.Error())
	}
	return failure(err)
}

func no(code imap.ResponseCode, text string) error {
	return &imap.Error{Type: imap.StatusResponseTypeNo, Code: code, Text: text}
}

// background is the context of store calls. IMAP commands cannot be cancelled.
var background = context.Background()
