package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"crypto/rand"

	gosmtp "github.com/emersion/go-smtp"

	"github.com/infoma-tech/holub/internal/address"
	"github.com/infoma-tech/holub/internal/message"
	"github.com/infoma-tech/holub/internal/smtp"
	"github.com/infoma-tech/holub/internal/store"
)

// draft is a message in the composer. Its Message-ID stays the same from the
// first save until it is sent, so it tells drafts apart.
type draft struct {
	message.Message
	Addresses []string // that the user can send from
	Suggested []string // recipients
	Files     []file
	Answers   int64  // the message that this one replies to, or 0
	Back      string // where the user came from
}

// file is an attachment that is already stored, in a draft or in the message
// that is forwarded.
type file struct {
	message.Part
	Message int64
	Draft   bool
}

// draftFile starts the names of files in the draft that is being written. They go
// by Content-ID, because every save makes a new message of the draft.
const draftFile = "draft/"

func (f file) ref() string {
	if f.Draft {
		return draftFile + f.ContentID
	}
	return fmt.Sprintf("%d/%d", f.Message, f.Index)
}

// draftLink opens a draft in the composer. The Message-ID stays valid when the
// draft is saved again.
func draftLink(m store.Message) string {
	if m.MessageID == "" {
		return fmt.Sprintf("/compose?draft=%d", m.ID)
	}
	return "/compose?draft=" + url.QueryEscape(m.MessageID)
}

func (f file) href() string { return fmt.Sprintf("/message/%d/part/%d", f.Message, f.Index) }

func (r *request) compose() error {
	query := r.URL.Query()
	d := draft{Addresses: r.user.Addresses, Back: back(r.Referer(), r.Host)}
	d.MessageID = strings.ToLower(rand.Text()) + "@" + r.h.Config.Hostname
	d.From = []*mail.Address{{Address: r.user.Address}}
	if to := query.Get("to"); to != "" {
		d.To = people(to)
	}
	title := tr(r.ctx, "New message", "Новий лист")
	for _, kind := range []string{"draft", "reply", "all", "forward"} {
		if !query.Has(kind) {
			continue
		}
		id, err := strconv.ParseInt(query.Get(kind), 10, 64)
		if err != nil && kind == "draft" {
			m, _, err := r.account.Draft(r.ctx, query.Get(kind))
			if err != nil {
				return err
			}
			id = m.ID
		} else if err != nil {
			return errNotFound
		}
		m, f, err := r.openMessage(id)
		if err != nil {
			return err
		}
		original := message.Read(f)
		_ = f.Close()
		if kind == "draft" {
			d.load(m, original)
			break
		}
		for _, a := range slices.Concat(original.To, original.Cc) {
			if r.isMine(a.Address) {
				d.From[0].Address = strings.ToLower(a.Address)
				break
			}
		}
		if original.MessageID != "" {
			d.References = append(original.References, original.MessageID)
		}
		if kind == "forward" {
			title = tr(r.ctx, "Forward", "Переслати")
			d.forward(r.ctx, m, original)
		} else {
			title = tr(r.ctx, "Reply", "Відповідь")
			d.reply(r, original, kind == "all")
			d.Answers = m.ID
		}
		break
	}
	list, err := r.account.Correspondents(r.ctx, 300)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, header := range list {
		for _, a := range people(header) {
			if key := strings.ToLower(a.Address); strings.Contains(key, "@") && !seen[key] && !r.isMine(key) {
				seen[key] = true
				d.Suggested = append(d.Suggested, written(a))
			}
		}
	}
	r.still = true
	return r.page(title, composePage(title, d))
}

// back accepts only addresses of mail pages here.
func back(referer, host string) string {
	if _, path, ok := strings.Cut(referer, "://"+host); ok && strings.HasPrefix(path, "/mail/") {
		return path
	}
	return "/"
}

func (d *draft) load(m store.Message, original *message.Message) {
	id := d.MessageID
	from := d.From
	d.Message = *original
	if d.MessageID == "" {
		d.MessageID = id
	}
	if len(d.From) == 0 {
		d.From = from
	}
	if d.Text == "" {
		d.Text = message.HTMLText(strings.NewReader(d.HTML), 1<<20)
	}
	d.Text = strings.TrimRight(d.Text, "\r\n") // a message always ends with a line break
	for _, p := range original.Parts {
		d.Files = append(d.Files, file{p, m.ID, len(p.ContentID) == draftFileID})
	}
}

func prefixed(prefix, subject string) string {
	if len(subject) >= len(prefix) && strings.EqualFold(subject[:len(prefix)], prefix) {
		return subject
	}
	return prefix + " " + subject
}

func plain(m *message.Message) string {
	if strings.TrimSpace(m.Text) != "" {
		return strings.TrimSpace(m.Text)
	}
	return message.HTMLText(strings.NewReader(m.HTML), 1<<20)
}

func (d *draft) reply(r *request, original *message.Message, all bool) {
	d.Subject = prefixed("Re:", original.Subject)
	d.To = original.ReplyTo
	if len(d.To) == 0 {
		d.To = original.From
	}
	mine := func(a *mail.Address) bool { return r.isMine(a.Address) }
	if len(original.From) > 0 && mine(original.From[0]) {
		d.To = original.To // a second message to the same people
	}
	if all {
		for _, a := range slices.Concat(original.To, original.Cc) {
			known := slices.ContainsFunc(slices.Concat(d.To, d.Cc), func(b *mail.Address) bool { return strings.EqualFold(a.Address, b.Address) })
			if !mine(a) && !known {
				d.Cc = append(d.Cc, a)
			}
		}
	}
	who := "?"
	if len(original.From) > 0 {
		who = name(original.From[0])
	}
	var b strings.Builder
	fmt.Fprintf(&b, tr(r.ctx, "\n\nOn %s, %s wrote:\n", "\n\n%s, %s пише:\n"), longTime(r.ctx, original.Date), who)
	for line := range strings.SplitSeq(plain(original), "\n") {
		if strings.HasPrefix(line, ">") {
			b.WriteString(">" + line + "\n")
		} else {
			b.WriteString(strings.TrimRight("> "+line, " ") + "\n")
		}
	}
	d.Text = b.String()
}

func (d *draft) forward(ctx context.Context, m store.Message, original *message.Message) {
	d.Subject = prefixed("Fwd:", original.Subject)
	line := func(label string, list []*mail.Address) string {
		var names []string
		for _, a := range list {
			names = append(names, written(a))
		}
		if len(names) == 0 {
			return ""
		}
		return label + ": " + strings.Join(names, ", ") + "\n"
	}
	d.Text = "\n\n---------- " + tr(ctx, "Forwarded message", "Переслане повідомлення") + " ----------\n" +
		line(tr(ctx, "From", "Від"), original.From) +
		tr(ctx, "Date", "Дата") + ": " + longTime(ctx, original.Date) + "\n" +
		tr(ctx, "Subject", "Тема") + ": " + original.Subject + "\n" +
		line(tr(ctx, "To", "Кому"), original.To) + line(tr(ctx, "Cc", "Копія"), original.Cc) + "\n" + plain(original) + "\n"
	for _, p := range original.Parts {
		d.Files = append(d.Files, file{p, m.ID, false})
	}
}

// problem is something wrong with a message that the user can put right.
type problem string

func (p problem) Error() string { return string(p) }

// written reads the form of the composer. If strict is not set, recipients that
// are not addresses yet are left out.
func (r *request) written(strict bool) (m message.Message, files []message.Attachment, err error) {
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		return m, nil, err
	}
	form := r.PostForm
	m = message.Message{
		Subject:    strings.TrimSpace(form.Get("subject")),
		Date:       time.Now(),
		MessageID:  strings.Join(strings.Fields(form.Get("key")), ""),
		References: strings.Fields(form.Get("references")),
		Text:       form.Get("text"),
	}
	if m.MessageID == "" {
		return m, nil, errNotFound
	}
	from := form.Get("from")
	if !r.isMine(from) {
		from = r.user.Address
	}
	m.From = []*mail.Address{{Name: r.user.Name, Address: from}}
	for key, list := range map[string]*[]*mail.Address{"to": &m.To, "cc": &m.Cc, "bcc": &m.Bcc} {
		for _, s := range form[key] {
			a, ok := parseWritten(s)
			if ok {
				*list = append(*list, a)
			} else if strict {
				return m, nil, problem(tr(r.ctx, "Not an address: ", "Це не адреса: ") + s)
			}
		}
	}
	for _, ref := range form["keep"] {
		a, err := r.keep(m.MessageID, ref)
		if err != nil {
			return m, nil, err
		}
		files = append(files, a)
	}
	if r.MultipartForm != nil {
		for _, f := range r.MultipartForm.File["file"] {
			files = append(files, upload(f))
		}
	}
	return m, files, nil
}

func parseWritten(s string) (*mail.Address, bool) {
	s = strings.TrimSpace(s)
	a := &mail.Address{Address: s}
	if i := strings.LastIndexByte(s, '<'); i >= 0 && strings.HasSuffix(s, ">") {
		a.Name, a.Address = strings.Trim(s[:i], "\" "), strings.TrimSpace(s[i+1:len(s)-1])
	}
	_, err := address.Parse(a.Address)
	return a, err == nil
}

// draftFileID is the length of the Content-IDs that saving gives to files.
const draftFileID = 26

// keep finds a file that is already stored.
func (r *request) keep(key, ref string) (message.Attachment, error) {
	if id, ok := strings.CutPrefix(ref, draftFile); ok {
		m, ok, err := r.account.Draft(r.ctx, key)
		if err != nil {
			return message.Attachment{}, err
		} else if !ok {
			return message.Attachment{}, errNotFound
		}
		f, err := r.account.OpenBlob(m.Blob)
		if err != nil {
			return message.Attachment{}, err
		}
		parts := message.Read(f).Parts
		_ = f.Close()
		i := slices.IndexFunc(parts, func(p message.Part) bool { return p.ContentID == id })
		if i < 0 {
			return message.Attachment{}, errNotFound
		}
		a, err := r.attachment(m, parts[i].Index)
		a.ContentID = id // the page may not have heard of the last save
		return a, err
	}
	idText, indexText, _ := strings.Cut(ref, "/")
	id, err := strconv.ParseInt(idText, 10, 64)
	index, err2 := strconv.Atoi(indexText)
	if err != nil || err2 != nil {
		return message.Attachment{}, errNotFound
	}
	list, err := r.account.MessagesByID(r.ctx, []int64{id})
	if err != nil {
		return message.Attachment{}, err
	} else if len(list) == 0 {
		return message.Attachment{}, errNotFound
	}
	return r.attachment(list[0], index)
}

func (r *request) attachment(m store.Message, index int) (message.Attachment, error) {
	read := func(use func(message.Part, io.Reader) error) error {
		f, err := r.account.OpenBlob(m.Blob)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		return message.OpenPart(f, index, use)
	}
	var a message.Attachment
	err := read(func(p message.Part, _ io.Reader) error { a.Name, a.Type = p.Name, p.Type; return nil })
	a.WriteTo = func(w io.Writer) error {
		return read(func(_ message.Part, content io.Reader) error { _, err := io.Copy(w, content); return err })
	}
	return a, err
}

func upload(f *multipart.FileHeader) message.Attachment {
	kind, _, err := mime.ParseMediaType(f.Header.Get("Content-Type"))
	if err != nil {
		kind = mime.TypeByExtension(filepath.Ext(f.Filename))
	}
	return message.Attachment{Name: f.Filename, Type: kind, WriteTo: func(w io.Writer) error {
		content, err := f.Open()
		if err != nil {
			return err
		}
		defer func() { _ = content.Close() }()
		_, err = io.Copy(w, content)
		return err
	}}
}

// saveDraft stores what is in the composer, and answers with the files that are
// stored now. The page keeps everything else as the user typed it.
func (r *request) saveDraft() error {
	m, files, err := r.written(false)
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	if err != nil {
		return err
	}
	// Through a file, because attachments can come from the draft that this one
	// replaces.
	f, err := os.CreateTemp(r.h.Submission.TempDir, "draft-")
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}()
	for i := range files {
		if files[i].ContentID == "" {
			files[i].ContentID = strings.ToLower(rand.Text())
		}
	}
	if err := m.Write(f, files); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	id, err := r.account.SaveDraft(r.ctx, f)
	if errors.Is(err, store.ErrSent) {
		r.w.WriteHeader(http.StatusNoContent)
		return nil
	} else if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	var stored []file
	for _, p := range message.Read(f).Parts {
		stored = append(stored, file{p, id, true})
	}
	r.w.Header().Set("Datastar-Mode", "replace")
	return render(r.ctx, r.w, http.StatusOK, draftAnswer(stored, tr(r.ctx, "Saved at ", "Збережено о ")+local(r.ctx, time.Now()).Format("15:04")))
}

func (r *request) discardDraft() error {
	if err := r.account.DiscardDraft(r.ctx, r.PostFormValue("key")); err != nil {
		return err
	}
	return r.done(formBack(r), tr(r.ctx, "Draft deleted", "Чернетку видалено"))
}

func formBack(r *request) string {
	return back("://"+r.PostFormValue("back"), "")
}

func (r *request) send() error {
	err := r.trySend()
	var refused *gosmtp.SMTPError
	var wrong problem
	text := ""
	switch {
	case err == nil:
		return r.done(formBack(r), tr(r.ctx, "Sent", "Надіслано"))
	case errors.Is(err, store.ErrSent):
		return r.done(formBack(r), tr(r.ctx, "Already sent", "Уже надіслано"))
	case errors.As(err, &wrong):
		text = string(wrong)
	case errors.As(err, &refused):
		text = refused.Message
	default:
		return err
	}
	// Only the explanation changes, so that nothing typed is lost.
	r.w.Header().Set("Datastar-Mode", "replace")
	return render(r.ctx, r.w, http.StatusOK, composeProblem(text))
}

func (r *request) trySend() error {
	m, files, err := r.written(true)
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	if err != nil {
		return err
	}
	out := smtp.Mail{Account: r.user.ID, Sender: m.From[0].Address}
	for _, a := range slices.Concat(m.To, m.Cc, m.Bcc) {
		to, err := r.h.Submission.CheckRecipient(a.Address)
		if refused, ok := errors.AsType[*gosmtp.SMTPError](err); ok && refused.Code >= 500 {
			return problem(tr(r.ctx, "No such address: ", "Такої адреси немає: ") + a.Address)
		} else if err != nil {
			return err
		}
		if !slices.Contains(out.Recipients, to) {
			out.Recipients = append(out.Recipients, to)
		}
	}
	if len(out.Recipients) == 0 {
		return problem(tr(r.ctx, "Add a recipient.", "Додайте одержувача."))
	}
	if err := r.h.Submission.Submit(out, func(w io.Writer) error { return m.Write(w, files) }); err != nil {
		return err
	}
	if id, err := strconv.ParseInt(r.PostForm.Get("answers"), 10, 64); err == nil && id != 0 {
		r.markAnswered(id)
	}
	return nil
}

// markAnswered shows other mail programs that there is a reply. The message is
// sent by now, so a failure only goes to the log.
func (r *request) markAnswered(id int64) {
	list, err := r.account.MessagesByID(r.ctx, []int64{id})
	if err == nil && len(list) == 1 {
		err = r.account.UpdateFlags(r.ctx, list[0].Mailbox, []int64{id}, store.AddFlags, []string{`\Answered`})
	}
	if err != nil {
		r.h.Log.Error("mark message as answered", "err", err)
	}
}
