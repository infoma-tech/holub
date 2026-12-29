// Package imap lets mail clients read the store over IMAP4rev1 and rev2.
package imap

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"

	"github.com/infoma-tech/interceptor/internal/store"
)

// Server serves mail clients. Its listener must speak TLS already: there is no
// STARTTLS, which RFC 8314 advises against.
type Server struct {
	Store *store.Store
	Log   *slog.Logger
	// InsecureAuth allows logins without TLS, for tests.
	InsecureAuth bool
}

// maxAppend is the size limit of an uploaded message.
const maxAppend = 50 << 20

func (s *Server) New() *imapserver.Server {
	return imapserver.New(&imapserver.Options{
		NewSession: func(c *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &session{server: s, conn: c, log: s.Log.With("remote", c.NetConn().RemoteAddr().String())}, nil, nil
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
