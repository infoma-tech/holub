package imap

import (
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"

	"github.com/infoma-tech/holub/internal/store"
)

type session struct {
	server *Server
	conn   *imapserver.Conn
	log    *slog.Logger

	// The library runs one command at a time, but when a connection breaks it
	// can call Close while Idle still runs.
	mu      sync.Mutex
	account *store.Account // nil before login and after Close
	release func()
	since   time.Time // of the login
	view    *view     // nil if no mailbox is selected
}

var _ imapserver.SessionIMAP4rev2 = (*session)(nil)

func (s *session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.account != nil {
		s.release()
		s.account = nil
		s.log.Info("imap session ended", "duration_ms", time.Since(s.since).Milliseconds())
	}
	return nil
}

func (s *session) Login(username, password string) error {
	id, err := s.server.Store.Login(background, username, password)
	if errors.Is(err, store.ErrLogin) {
		s.log.Info("imap login failed", "user", username)
		s.server.Metrics.Login("imap", false)
		return imapserver.ErrAuthFailed
	} else if err != nil {
		return err
	}
	account, release, err := s.server.Store.Account(background, id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.account, s.release, s.since = account, release, time.Now()
	s.log = s.log.With("account", id)
	s.log.Info("imap login", "user", username)
	s.server.Metrics.Login("imap", true)
	return nil
}

func (s *session) AppendLimit() uint32 { return maxAppend }

func (s *session) Namespace() (*imap.NamespaceData, error) {
	return &imap.NamespaceData{Personal: []imap.NamespaceDescriptor{{Delim: '/'}}}, nil
}

func (s *session) Select(path string, options *imap.SelectOptions) (*imap.SelectData, error) {
	m, err := s.account.Mailbox(background, path)
	if err != nil {
		return nil, failure(err)
	}
	v, err := openView(s.account, m.ID, options.ReadOnly)
	if err != nil {
		return nil, err
	}
	data := &imap.SelectData{
		Flags:          toFlags(v.known),
		PermanentFlags: append(toFlags(v.known), imap.FlagWildcard),
		NumMessages:    uint32(len(v.entries)),
		UIDNext:        imap.UID(m.UIDNext),
		UIDValidity:    m.UIDValidity,
	}
	if n := len(v.entries); n > 0 { // more can have come since the mailbox was read
		data.UIDNext = max(data.UIDNext, imap.UID(v.entries[n-1].uid+1))
	}
	if i := slices.IndexFunc(v.entries, func(e *entry) bool { return !slices.Contains(e.flags, `\Seen`) }); i >= 0 {
		data.FirstUnseenSeqNum = uint32(i + 1)
	}
	if options.ReadOnly {
		data.PermanentFlags = nil
	}
	if s.conn.EnabledCaps().Has(imap.CapIMAP4rev2) {
		data.List = &imap.ListData{Delim: '/', Mailbox: m.Path}
	}
	s.view = v
	return data, nil
}

func (s *session) Unselect() error {
	s.view = nil
	return nil
}

func (s *session) Create(path string, _ *imap.CreateOptions) error {
	// A final delimiter says that mailboxes will be created below this one.
	return failure(s.account.CreateMailbox(background, strings.TrimSuffix(path, "/")))
}

func (s *session) Delete(path string) error {
	return failure(s.account.DeleteMailbox(background, path))
}

func (s *session) Rename(from, to string, _ *imap.RenameOptions) error {
	return failure(s.account.RenameMailbox(background, from, to))
}

func (s *session) Subscribe(path string) error {
	return failure(s.account.Subscribe(background, path, true))
}

func (s *session) Unsubscribe(path string) error {
	err := s.account.Subscribe(background, path, false)
	if errors.Is(err, store.ErrNoMailbox) {
		return nil // deleted, and with it the subscription
	}
	return failure(err)
}

var roleAttrs = map[store.Role]imap.MailboxAttr{
	store.Drafts:  imap.MailboxAttrDrafts,
	store.Sent:    imap.MailboxAttrSent,
	store.Archive: imap.MailboxAttrArchive,
	store.Junk:    imap.MailboxAttrJunk,
	store.Trash:   imap.MailboxAttrTrash,
}

func (s *session) List(w *imapserver.ListWriter, ref string, patterns []string, options *imap.ListOptions) error {
	if len(patterns) == 0 { // asks for the delimiter
		return w.WriteList(&imap.ListData{Attrs: []imap.MailboxAttr{imap.MailboxAttrNoSelect}, Delim: '/'})
	}
	list, err := s.account.Mailboxes(background)
	if err != nil {
		return err
	}
	for _, m := range list {
		if !slices.ContainsFunc(patterns, func(p string) bool { return imapserver.MatchList(m.Path, '/', ref, p) }) {
			continue
		}
		data := &imap.ListData{Delim: '/', Mailbox: m.Path}
		children, subscribedBelow := false, false
		for _, c := range list {
			if strings.HasPrefix(c.Path, m.Path+"/") {
				children = true
				subscribedBelow = subscribedBelow || c.Subscribed
			}
		}
		if options.SelectSubscribed && !m.Subscribed {
			if !options.SelectRecursiveMatch || !subscribedBelow {
				continue
			}
		}
		if options.SelectRecursiveMatch && subscribedBelow {
			data.ChildInfo = &imap.ListDataChildInfo{Subscribed: true}
		}
		attr, special := roleAttrs[m.Role]
		if options.SelectSpecialUse && !special {
			continue
		}
		if special {
			data.Attrs = append(data.Attrs, attr)
		}
		if children {
			data.Attrs = append(data.Attrs, imap.MailboxAttrHasChildren)
		} else {
			data.Attrs = append(data.Attrs, imap.MailboxAttrHasNoChildren)
		}
		if m.Subscribed && (options.SelectSubscribed || options.ReturnSubscribed) {
			data.Attrs = append(data.Attrs, imap.MailboxAttrSubscribed)
		}
		if options.ReturnStatus != nil {
			if data.Status, err = s.status(m, options.ReturnStatus); err != nil {
				return err
			}
		}
		if err := w.WriteList(data); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) Status(path string, options *imap.StatusOptions) (*imap.StatusData, error) {
	m, err := s.account.Mailbox(background, path)
	if err != nil {
		return nil, failure(err)
	}
	return s.status(m, options)
}

func (s *session) status(m store.Mailbox, options *imap.StatusOptions) (*imap.StatusData, error) {
	st, err := s.account.MailboxStatus(background, m.ID)
	if err != nil {
		return nil, err
	}
	data := &imap.StatusData{Mailbox: m.Path, UIDNext: imap.UID(m.UIDNext), UIDValidity: m.UIDValidity}
	if options.NumMessages {
		data.NumMessages = &st.Messages
	}
	if options.NumUnseen {
		data.NumUnseen = &st.Unseen
	}
	if options.NumDeleted {
		data.NumDeleted = &st.Deleted
	}
	if options.Size {
		data.Size = &st.Size
	}
	if options.NumRecent {
		data.NumRecent = new(uint32) // obsolete, and never set here
	}
	return data, nil
}

func (s *session) Append(path string, r imap.LiteralReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	at := options.Time
	if at.IsZero() {
		at = time.Now()
	}
	// Before the upload, which can be long.
	if _, err := s.account.Mailbox(background, path); err != nil {
		return nil, missingTarget(err)
	}
	m, uid, err := s.account.Append(background, path, r, fromFlags(options.Flags), at)
	if err != nil {
		return nil, missingTarget(err)
	}
	return &imap.AppendData{UID: imap.UID(uid), UIDValidity: m.UIDValidity}, nil
}

func (s *session) Poll(w *imapserver.UpdateWriter, allowExpunge bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.account == nil || s.view == nil {
		return nil
	}
	return s.view.poll(s.account, w, allowExpunge)
}

func (s *session) Idle(w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	s.mu.Lock()
	account := s.account
	s.mu.Unlock()
	if account == nil {
		return nil
	}
	changed, stopWatch := account.Watch()
	defer stopWatch()
	for {
		if err := s.Poll(w, true); err != nil {
			return err
		}
		select {
		case <-changed:
		case <-stop:
			return nil
		}
	}
}

func (s *session) writable() error {
	if s.view.readOnly {
		return no(imap.ResponseCodeCannot, "The mailbox is open read-only")
	}
	return nil
}

func (s *session) Expunge(_ *imapserver.ExpungeWriter, uids *imap.UIDSet) error {
	if err := s.writable(); err != nil {
		return err
	}
	var set imap.NumSet = imap.UIDSet{{Start: 1, Stop: 0}}
	if uids != nil {
		set = *uids
	}
	// The client gets its responses from the poll that follows.
	return s.account.Expunge(background, s.view.mailbox, ids(s.view.pick(set)))
}

func (s *session) Store(_ *imapserver.FetchWriter, set imap.NumSet, change *imap.StoreFlags, _ *imap.StoreOptions) error {
	if err := s.writable(); err != nil {
		return err
	}
	op := map[imap.StoreFlagsOp]store.FlagOp{
		imap.StoreFlagsSet: store.SetFlags,
		imap.StoreFlagsAdd: store.AddFlags,
		imap.StoreFlagsDel: store.RemoveFlags,
	}[change.Op]
	flags := fromFlags(change.Flags)
	list := s.view.pick(set)
	if err := s.account.UpdateFlags(background, s.view.mailbox, ids(list), op, flags); err != nil {
		return err
	}
	for _, n := range list {
		if change.Silent {
			// The client assumes this result. If another client interfered, the poll
			// sees a difference and reports it.
			n.flags = store.MergeFlags(n.flags, op, flags)
		} else {
			n.tell = true // by the poll that follows
		}
	}
	return nil
}

func (s *session) Copy(set imap.NumSet, path string) (*imap.CopyData, error) {
	dest, copied, err := s.account.Copy(background, s.view.mailbox, ids(s.view.pick(set)), path)
	if err != nil {
		return nil, missingTarget(err)
	}
	return copyData(dest, copied), nil
}

func (s *session) Move(w *imapserver.MoveWriter, set imap.NumSet, path string) error {
	if err := s.writable(); err != nil {
		return err
	}
	dest, moved, err := s.account.Move(background, s.view.mailbox, ids(s.view.pick(set)), path)
	if err != nil {
		return missingTarget(err)
	}
	if data := copyData(dest, moved); data != nil {
		return w.WriteCopyData(data)
	}
	return nil
}

func copyData(dest store.Mailbox, list []store.Moved) *imap.CopyData {
	if len(list) == 0 {
		return nil
	}
	data := &imap.CopyData{UIDValidity: dest.UIDValidity}
	for _, m := range list {
		data.SourceUIDs.AddNum(imap.UID(m.From))
		data.DestUIDs.AddNum(imap.UID(m.To))
	}
	return data
}
