package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/infoma-tech/ruta"

	"github.com/infoma-tech/holub/internal/message"
	"github.com/infoma-tech/holub/internal/store"
)

const (
	pageSize  = 50
	maxListed = 2000
)

// mailbox is an entry of the navigation.
type mailbox struct {
	store.Mailbox
	Count uint32 // unread, or all for drafts
	Shown string // the path, if it starts with a mailbox that has a role
}

func (m mailbox) id() string { return strconv.FormatInt(m.ID, 10) }

var roles = []store.Role{store.Inbox, store.Drafts, store.Sent, store.Archive, store.Junk, store.Trash}

// title is the name to show. Mailboxes with a role have one in every language.
func (m mailbox) title(ctx context.Context) string {
	switch m.Role {
	case store.Inbox:
		return tr(ctx, "Inbox", "Вхідні")
	case store.Drafts:
		return tr(ctx, "Drafts", "Чернетки")
	case store.Sent:
		return tr(ctx, "Sent", "Надіслані")
	case store.Archive:
		return tr(ctx, "Archive", "Архів")
	case store.Junk:
		return tr(ctx, "Spam", "Спам")
	case store.Trash:
		return tr(ctx, "Trash", "Кошик")
	}
	return cmp.Or(m.Shown, m.Path)
}

// named gives the mailboxes inside those with a role a path in the language of
// the user.
func named(ctx context.Context, list []store.Mailbox) []mailbox {
	top := map[string]mailbox{}
	var out []mailbox
	for _, m := range list {
		if m.Role != "" {
			top[m.Path] = mailbox{Mailbox: m}
		}
	}
	for _, m := range list {
		entry := mailbox{Mailbox: m}
		first, rest, inside := strings.Cut(m.Path, "/")
		if around, ok := top[first]; ok && inside {
			entry.Shown = around.title(ctx) + "/" + rest
		}
		out = append(out, entry)
	}
	return out
}

func (m mailbox) icon() ruta.IconName {
	switch m.Role {
	case store.Inbox:
		return ruta.IconInbox
	case store.Drafts:
		return ruta.IconPencil
	case store.Sent:
		return ruta.IconSend
	case store.Archive:
		return ruta.IconPackage
	case store.Junk:
		return ruta.IconBan
	case store.Trash:
		return ruta.IconTrash
	}
	return ruta.IconFileText
}

// mailboxes returns those with a role first, in the usual order.
func (r *request) mailboxes() ([]mailbox, error) {
	list, err := r.account.Mailboxes(r.ctx)
	if err != nil {
		return nil, err
	}
	var out []mailbox
	for _, entry := range named(r.ctx, list) {
		m := entry.Mailbox
		status, err := r.account.MailboxStatus(r.ctx, m.ID)
		if err != nil {
			return nil, err
		}
		entry.Count = status.Unseen
		if m.Role == store.Drafts {
			entry.Count = status.Messages
		}
		out = append(out, entry)
	}
	rank := func(m mailbox) int {
		if i := slices.Index(roles, m.Role); i >= 0 {
			return i
		}
		return len(roles)
	}
	slices.SortStableFunc(out, func(a, b mailbox) int { return rank(a) - rank(b) })
	return out, nil
}

// mailbox returns the one that the URL names.
func (r *request) mailbox() (mailbox, error) {
	list, err := r.account.Mailboxes(r.ctx)
	if err != nil {
		return mailbox{}, err
	}
	for _, m := range named(r.ctx, list) {
		if m.id() == r.PathValue("mailbox") {
			return m, nil
		}
	}
	return mailbox{}, errNotFound
}

// withRole returns the path of a mailbox that always exists.
func (r *request) withRole(role store.Role) (store.Mailbox, error) {
	list, err := r.account.Mailboxes(r.ctx)
	if err != nil {
		return store.Mailbox{}, err
	}
	for _, m := range list {
		if m.Role == role {
			return m, nil
		}
	}
	return store.Mailbox{}, fmt.Errorf("no mailbox %s", role)
}

func (r *request) home() error {
	inbox, err := r.withRole(store.Inbox)
	if err != nil {
		return err
	}
	http.Redirect(r.w, r.Request, fmt.Sprintf("/mail/%d", inbox.ID), http.StatusSeeOther)
	return nil
}

// view is what a page of mail shows, as in its URL.
type view struct {
	Mailbox mailbox
	Thread  int64  // the open one, or 0
	Search  string // in all mailboxes
	Limit   int
}

func (r *request) view() (v view, err error) {
	if v.Mailbox, err = r.mailbox(); err != nil {
		return v, err
	}
	if s := r.PathValue("thread"); s != "" {
		if v.Thread, err = strconv.ParseInt(s, 10, 64); err != nil {
			return v, errNotFound
		}
	}
	query := r.URL.Query()
	v.Search = strings.TrimSpace(query.Get("q"))
	v.Limit, _ = strconv.Atoi(query.Get("n"))
	v.Limit = min(max(v.Limit, pageSize), maxListed)
	return v, nil
}

func (v view) query() string {
	q := url.Values{}
	if v.Search != "" {
		q.Set("q", v.Search)
	}
	if v.Limit > pageSize {
		q.Set("n", strconv.Itoa(v.Limit))
	}
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}

func (v view) list() string { return fmt.Sprintf("/mail/%d%s", v.Mailbox.ID, v.query()) }
func (v view) open(thread int64) string {
	return fmt.Sprintf("/mail/%d/%d%s", v.Mailbox.ID, thread, v.query())
}
func (v view) more() string {
	v.Limit += pageSize
	if v.Thread != 0 {
		return v.open(v.Thread)
	}
	return v.list()
}

// row is a thread in the list.
type row struct {
	Thread      int64
	Href        string
	Names       string
	Count       int
	Last        store.Message
	Subject     string
	Unread      bool
	Starred     bool
	Attachments bool
}

// in tells whether a message belongs to what the view shows.
func (v view) in(m store.Message, hidden []int64) bool {
	if v.Search != "" {
		return true
	}
	return m.Mailbox == v.Mailbox.ID || !slices.Contains(hidden, m.Mailbox) && !slices.Contains(hidden, v.Mailbox.ID)
}

// hidden returns the mailboxes whose messages do not show up in threads
// elsewhere: spam and trash.
func (r *request) hidden() ([]int64, error) {
	list, err := r.account.Mailboxes(r.ctx)
	var ids []int64
	for _, m := range list {
		if m.Role == store.Junk || m.Role == store.Trash {
			ids = append(ids, m.ID)
		}
	}
	return ids, err
}

func (r *request) rows(v view, hidden []int64) (rows []row, more bool, err error) {
	var threads []int64
	if v.Search != "" {
		found, err := r.account.Search(r.ctx, v.Search, 4*v.Limit)
		if err != nil {
			return nil, false, err
		}
		for _, m := range found {
			if !slices.Contains(threads, m.Thread) {
				threads = append(threads, m.Thread)
			}
		}
	} else if threads, err = r.account.Threads(r.ctx, v.Mailbox.ID, v.Limit+1); err != nil {
		return nil, false, err
	}
	if more = len(threads) > v.Limit; more {
		threads = threads[:v.Limit]
	}
	more = more && v.Limit < maxListed
	list, err := r.account.ThreadMessages(r.ctx, threads)
	if err != nil {
		return nil, false, err
	}
	byThread := map[int64][]store.Message{}
	for _, m := range list {
		if v.in(m, hidden) {
			byThread[m.Thread] = append(byThread[m.Thread], m)
		}
	}
	for _, id := range threads {
		if messages := unique(byThread[id]); len(messages) > 0 {
			rows = append(rows, r.row(v, messages))
		}
	}
	return rows, more, nil
}

// unique leaves out the second copy of mail that the user sent to themselves.
func unique(list []store.Message) []store.Message {
	seen := map[string]bool{}
	var out []store.Message
	for _, m := range list {
		if m.MessageID == "" || !seen[m.MessageID] {
			out = append(out, m)
		}
		seen[m.MessageID] = true
	}
	return out
}

func (r *request) row(v view, messages []store.Message) row {
	out := row{Count: len(messages), Last: messages[len(messages)-1]}
	out.Thread = out.Last.Thread
	out.Href = v.open(out.Thread)
	if v.Mailbox.Role == store.Drafts && v.Search == "" {
		for _, m := range messages {
			if m.Mailbox == v.Mailbox.ID {
				out.Href = draftLink(m)
			}
		}
	}
	if out.Subject = messages[0].Subject; out.Subject == "" {
		out.Subject = tr(r.ctx, "(no subject)", "(без теми)")
	}
	var names []string
	add := func(s string) {
		if !slices.Contains(names, s) {
			names = append(names, s)
		}
	}
	outgoing := v.Mailbox.Role == store.Sent || v.Mailbox.Role == store.Drafts
	for _, m := range messages {
		out.Unread = out.Unread || !m.Seen()
		out.Starred = out.Starred || m.Has(`\Flagged`)
		out.Attachments = out.Attachments || m.Attachments
		if m.Mailbox == v.Mailbox.ID && !outgoing || v.Search != "" {
			out.Last = m
		}
		if outgoing {
			if m.Mailbox == v.Mailbox.ID {
				for _, a := range people(m.Recipients) {
					add(name(a))
				}
			}
			continue
		}
		for _, a := range people(m.Sender) {
			if r.isMine(a.Address) {
				add(tr(r.ctx, "me", "я"))
			} else {
				add(name(a))
			}
		}
	}
	if len(names) > 3 {
		names = append(names[:1], append([]string{"…"}, names[len(names)-2:]...)...)
	}
	out.Names = strings.Join(names, ", ")
	if outgoing {
		if out.Names == "" {
			out.Names = tr(r.ctx, "(no recipient)", "(без одержувача)")
		}
		out.Names = tr(r.ctx, "To: ", "Кому: ") + out.Names
	} else if strings.TrimSpace(out.Names) == "" {
		out.Names = tr(r.ctx, "(no sender)", "(без відправника)")
	}
	return out
}

func (r *request) isMine(address string) bool {
	return slices.ContainsFunc(r.user.Addresses, func(a string) bool { return strings.EqualFold(a, address) })
}

// shown is a message in the reader.
type shown struct {
	store.Message
	Content *message.Message
	Open    bool
	Draft   bool
}

func (m shown) from() *mail.Address {
	if len(m.Content.From) > 0 {
		return m.Content.From[0]
	}
	return &mail.Address{Name: "?"}
}

func (m shown) link(what string) string { return fmt.Sprintf("/message/%d/%s", m.ID, what) }

// files are the attachments, without the pictures that the HTML shows itself.
func (m shown) files() []message.Part {
	var out []message.Part
	for _, p := range m.Content.Parts {
		if p.ContentID == "" || !strings.Contains(m.Content.HTML, "cid:"+p.ContentID) {
			out = append(out, p)
		}
	}
	return out
}

type mailProps struct {
	view
	Rows     []row
	More     bool
	Messages []shown // of the open thread
	Unread   bool    // the open thread has mail that is not seen
	Starred  bool
	Folders  []mailbox // to move to
	Status   store.Status
}

func (r *request) mail() error {
	v, err := r.view()
	if err != nil {
		return err
	}
	hidden, err := r.hidden()
	if err != nil {
		return err
	}
	p := mailProps{view: v}
	if p.Rows, p.More, err = r.rows(v, hidden); err != nil {
		return err
	}
	if p.Status, err = r.account.MailboxStatus(r.ctx, v.Mailbox.ID); err != nil {
		return err
	}
	title := v.Mailbox.title(r.ctx)
	if v.Search != "" {
		title = v.Search
	}
	if v.Thread != 0 {
		list, err := r.account.ThreadMessages(r.ctx, []int64{v.Thread})
		if err != nil {
			return err
		}
		drafts, err := r.withRole(store.Drafts)
		if err != nil {
			return err
		}
		list = unique(slices.DeleteFunc(list, func(m store.Message) bool { return !v.in(m, hidden) }))
		for i, m := range list {
			content, err := r.read(m)
			if store.IsGone(err) {
				continue
			} else if err != nil {
				return err
			}
			p.Unread = p.Unread || !m.Seen()
			p.Starred = p.Starred || m.Has(`\Flagged`)
			p.Messages = append(p.Messages, shown{Message: m, Content: content, Open: !m.Seen() || i == len(list)-1, Draft: m.Mailbox == drafts.ID})
		}
		if len(p.Messages) == 0 { // moved or deleted, perhaps on another device
			http.Redirect(r.w, r.Request, v.list(), http.StatusSeeOther)
			return nil
		}
		if p.Messages[0].Subject != "" {
			title = p.Messages[0].Subject
		}
		if p.Folders, err = r.mailboxes(); err != nil {
			return err
		}
		p.Folders = slices.DeleteFunc(p.Folders, func(m mailbox) bool {
			return m.ID == v.Mailbox.ID || m.Role == store.Drafts || m.Role == store.Sent
		})
	}
	return r.page(title, mailPage(p))
}

func (r *request) read(m store.Message) (*message.Message, error) {
	f, err := r.account.OpenBlob(m.Blob)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return message.Read(f), nil
}

// act does something to threads: the one that is open, or those that are ticked
// in the list.
func (r *request) act() error {
	v, err := r.view()
	if err != nil {
		return err
	}
	if err := r.ParseForm(); err != nil {
		return err
	}
	var threads []int64
	for _, s := range r.PostForm["thread"] {
		if id, err := strconv.ParseInt(s, 10, 64); err == nil {
			threads = append(threads, id)
		}
	}
	messages, err := r.account.ThreadMessages(r.ctx, threads)
	if err != nil {
		return err
	}
	drafts, err := r.withRole(store.Drafts)
	if err != nil {
		return err
	}
	sent, err := r.withRole(store.Sent)
	if err != nil {
		return err
	}
	hidden, err := r.hidden()
	if err != nil {
		return err
	}
	do := r.PostForm.Get("do")
	if r.PostForm.Has("to") { // the menu of folders
		do = "move"
	}
	moves := do == "archive" || do == "trash" || do == "junk" || do == "inbox" || do == "move" || do == "destroy"
	ids := map[int64][]int64{} // by mailbox
	for _, m := range messages {
		// Moving takes along what is in this mailbox, or for a search result all
		// that others wrote. Marks apply to all that is shown.
		if moves && v.Search != "" && (m.Mailbox == drafts.ID || m.Mailbox == sent.ID) ||
			moves && v.Search == "" && m.Mailbox != v.Mailbox.ID || !v.in(m, hidden) {
			continue
		}
		ids[m.Mailbox] = append(ids[m.Mailbox], m.ID)
	}
	// The whole mailbox, but without mail that came after the page was shown.
	all := r.PostForm.Has("all") && v.Search == ""
	if all {
		newest, err := strconv.ParseInt(r.PostForm.Get("all"), 10, 64)
		if err != nil {
			return errNotFound
		}
		if ids, err = r.upTo(v.Mailbox.ID, newest); err != nil {
			return err
		}
	}
	each := func(f func(mailbox int64, ids []int64) error) error {
		for mailbox, list := range ids {
			if err := f(mailbox, list); err != nil {
				return err
			}
		}
		return nil
	}
	mark := func(op store.FlagOp, flag string) error {
		return each(func(mailbox int64, ids []int64) error {
			return r.account.UpdateFlags(r.ctx, mailbox, ids, op, []string{flag})
		})
	}
	move := func(to store.Mailbox) error {
		return each(func(mailbox int64, ids []int64) error {
			if mailbox == to.ID {
				return nil
			}
			_, _, err := r.account.Move(r.ctx, mailbox, ids, to.Path)
			return err
		})
	}
	moveTo := func(role store.Role) error {
		to, err := r.withRole(role)
		if err != nil {
			return err
		}
		return move(to)
	}

	back := v.list()
	stay := back // for what leaves the thread where it is
	if r.PostForm.Get("open") != "" && len(threads) == 1 {
		stay = v.open(threads[0])
	}
	many := all || len(threads) > 1
	switch do {
	case "read":
		return r.after(mark(store.AddFlags, `\Seen`), stay, "")
	case "unread":
		return r.after(mark(store.RemoveFlags, `\Seen`), back, "")
	case "star":
		return r.after(mark(store.AddFlags, `\Flagged`), stay, "")
	case "unstar":
		return r.after(mark(store.RemoveFlags, `\Flagged`), stay, "")
	case "archive":
		return r.after(moveTo(store.Archive), back, tr(r.ctx, "Archived", "Перенесено в архів"))
	case "trash":
		return r.after(moveTo(store.Trash), back, tr(r.ctx, "Moved to Trash", "Перенесено в кошик"))
	case "junk":
		return r.after(moveTo(store.Junk), back, tr(r.ctx, "Moved to Spam", "Перенесено в спам"))
	case "inbox":
		return r.after(moveTo(store.Inbox), back, tr(r.ctx, "Moved to Inbox", "Перенесено у вхідні"))
	case "destroy":
		if v.Mailbox.Role != store.Trash && v.Mailbox.Role != store.Junk && v.Mailbox.Role != store.Drafts || v.Search != "" {
			return errNotFound
		}
		text := tr(r.ctx, "Deleted", "Видалено")
		if !many && v.Mailbox.Role == store.Drafts {
			text = tr(r.ctx, "Draft deleted", "Чернетку видалено")
		}
		return r.after(each(func(mailbox int64, ids []int64) error { return r.account.Destroy(r.ctx, mailbox, ids) }), back, text)
	case "move":
		list, err := r.mailboxes()
		if err != nil {
			return err
		}
		for _, m := range list {
			if m.id() == r.PostForm.Get("to") {
				return r.after(move(m.Mailbox), back, tr(r.ctx, "Moved to ", "Перенесено: ")+m.title(r.ctx))
			}
		}
	}
	return errNotFound
}

// upTo returns the messages of a mailbox that are not newer than one of them.
func (r *request) upTo(mailbox, newest int64) (map[int64][]int64, error) {
	list, _, err := r.account.Entries(r.ctx, mailbox)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, e := range list {
		if e.ID <= newest {
			ids = append(ids, e.ID)
		}
	}
	return map[int64][]int64{mailbox: ids}, nil
}

func (r *request) after(err error, to, message string) error {
	if err != nil {
		return err
	}
	return r.done(to, message)
}

// seen marks the open thread as read. The page asks for it, so that a link that
// is only loaded in advance changes nothing.
func (r *request) seen() error {
	v, err := r.view()
	if err != nil {
		return err
	}
	messages, err := r.account.ThreadMessages(r.ctx, []int64{v.Thread})
	if err != nil {
		return err
	}
	hidden, err := r.hidden()
	if err != nil {
		return err
	}
	for _, m := range messages {
		if v.in(m, hidden) && !m.Seen() {
			if err := r.account.UpdateFlags(r.ctx, m.Mailbox, []int64{m.ID}, store.AddFlags, []string{`\Seen`}); err != nil {
				return err
			}
		}
	}
	r.w.WriteHeader(http.StatusNoContent)
	return nil
}

// empty destroys everything in Trash or Spam.
func (r *request) empty() error {
	v, err := r.view()
	if err != nil {
		return err
	}
	if v.Mailbox.Role != store.Trash && v.Mailbox.Role != store.Junk {
		return errNotFound
	}
	list, _, err := r.account.Entries(r.ctx, v.Mailbox.ID)
	if err != nil {
		return err
	}
	ids := make([]int64, len(list))
	for i, e := range list {
		ids[i] = e.ID
	}
	return r.after(r.account.Destroy(r.ctx, v.Mailbox.ID, ids), v.list(), tr(r.ctx, "Deleted for good", "Видалено назавжди"))
}

// open finds the message that the URL names.
func (r *request) open() (store.Message, *os.File, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.Message{}, nil, errNotFound
	}
	return r.openMessage(id)
}

func (r *request) openMessage(id int64) (store.Message, *os.File, error) {
	list, err := r.account.MessagesByID(r.ctx, []int64{id})
	if err != nil {
		return store.Message{}, nil, err
	} else if len(list) == 0 {
		return store.Message{}, nil, errNotFound
	}
	f, err := r.account.OpenBlob(list[0].Blob)
	return list[0], f, err
}

// messagePolicy shuts messages in: no scripts, no forms, and nothing loaded but
// styles and pictures. The parent page may look inside, to fit the frame.
const messagePolicy = "sandbox allow-same-origin allow-popups allow-popups-to-escape-sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:%s; form-action 'none'; base-uri 'none'; frame-ancestors 'self'"

// body shows the HTML of a message, for a frame.
func (r *request) body() error {
	m, f, err := r.open()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	content := message.Read(f)
	remote := r.URL.Query().Get("pictures") == "1"
	doc, _ := message.SafeHTML(content.HTML, remote, func(contentID string) (string, bool) {
		for _, p := range content.Parts {
			if p.ContentID == contentID {
				return fmt.Sprintf("/message/%d/part/%d", m.ID, p.Index), true
			}
		}
		return "", false
	})
	extra := ""
	if remote {
		extra = " http: https:"
	}
	r.w.Header().Set("Content-Security-Policy", fmt.Sprintf(messagePolicy, extra))
	r.w.Header().Set("Referrer-Policy", "no-referrer")
	r.w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(r.w, doc)
	return nil
}

// pictures can be shown by the browser. SVG is not one of them: it can run code.
var pictures = []string{"image/png", "image/jpeg", "image/gif", "image/webp", "image/avif"}

// part sends an attachment. Only pictures open in the browser, everything else
// is saved, because a file from a stranger must not run on our address.
func (r *request) part() error {
	_, f, err := r.open()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil {
		return errNotFound
	}
	err = message.OpenPart(f, index, func(p message.Part, content io.Reader) error {
		disposition, kind := "attachment", "application/octet-stream"
		if slices.Contains(pictures, p.Type) {
			disposition, kind = "inline", p.Type
		}
		h := r.w.Header()
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
		h.Set("Content-Type", kind)
		h.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": p.Name}))
		h.Set("Cache-Control", "private, max-age=86400")
		_, _ = io.Copy(r.w, content)
		return nil
	})
	if errors.Is(err, message.ErrNoPart) {
		return errNotFound
	}
	return err
}

func (r *request) source() error {
	_, f, err := r.open()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	r.w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	r.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.Copy(r.w, f)
	return nil
}
