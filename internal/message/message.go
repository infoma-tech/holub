// Package message reads and writes mail as people see it: addresses, text and
// attachments.
package message

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // decodes other charsets than UTF-8
	"github.com/emersion/go-message/mail"
)

// maxBody is how much text of a message is shown, in bytes.
const maxBody = 4 << 20

type Address = mail.Address

// Message is the content of a mail message.
type Message struct {
	From, ReplyTo, To, Cc, Bcc []*Address

	Subject    string
	Date       time.Time
	MessageID  string   // without angle brackets
	References []string // the messages before it in the conversation, oldest first
	Text       string   // empty if there is only HTML
	HTML       string   // as it came: not safe to show, see SafeHTML
	Parts      []Part   // attachments, and pictures inside the HTML
}

// Part is an attachment.
type Part struct {
	Index     int // for OpenPart
	Name      string
	Type      string // such as "image/png"
	ContentID string // how the HTML refers to it, if it does
	Size      int64  // decoded
}

// Read reads as much as it can. Broken mail is still mail, so what cannot be
// read is left out and never an error.
func Read(r io.Reader) *Message {
	m := &Message{}
	entity, err := message.Read(r)
	if entity == nil || (err != nil && !message.IsUnknownCharset(err)) {
		return m
	}
	h := mail.Header{Header: entity.Header}
	for key, list := range map[string]*[]*Address{"From": &m.From, "Reply-To": &m.ReplyTo, "To": &m.To, "Cc": &m.Cc, "Bcc": &m.Bcc} {
		*list, _ = h.AddressList(key)
	}
	if m.Subject, err = h.Subject(); err != nil {
		m.Subject = h.Get("Subject")
	}
	m.Date, _ = h.Date()
	m.MessageID, _ = h.MessageID()
	if m.References, _ = h.MsgIDList("References"); len(m.References) == 0 {
		m.References, _ = h.MsgIDList("In-Reply-To")
	}

	var text, html strings.Builder
	walk(entity, func(index int, part *message.Entity) bool {
		t, _, _ := part.Header.ContentType()
		if !IsAttachment(part.Header) && (t == "text/plain" || t == "text/html") {
			b := &text
			if t == "text/html" {
				b = &html
			}
			_, _ = io.Copy(b, io.LimitReader(part.Body, int64(max(0, maxBody-b.Len()))))
			return true
		}
		if strings.HasPrefix(t, "text/") && !IsAttachment(part.Header) {
			return true // another form of the text, for example text/watch-html
		}
		p := describe(index, part)
		p.Size, _ = io.Copy(io.Discard, part.Body)
		m.Parts = append(m.Parts, p)
		return true
	})
	m.Text = strings.ReplaceAll(strings.ToValidUTF8(text.String(), "\uFFFD"), "\r\n", "\n")
	m.HTML = strings.ToValidUTF8(html.String(), "\uFFFD")
	return m
}

// walk visits the parts that have no parts of their own, until visit returns
// false. Attached messages count as one part.
func walk(entity *message.Entity, visit func(index int, part *message.Entity) bool) {
	stop := errors.New("stop")
	index := 0
	_ = entity.Walk(func(_ []int, part *message.Entity, err error) error {
		if err != nil && !message.IsUnknownCharset(err) {
			return err
		}
		if t, _, _ := part.Header.ContentType(); strings.HasPrefix(t, "multipart/") {
			return nil
		}
		index++
		if !visit(index, part) {
			return stop
		}
		return nil
	})
}

// IsAttachment tells whether a part is a file and not the text of the message.
func IsAttachment(h message.Header) bool {
	disposition, params, _ := h.ContentDisposition()
	t, typeParams, _ := h.ContentType()
	if disposition == "attachment" {
		return true
	}
	return !strings.HasPrefix(t, "multipart/") && (!strings.HasPrefix(t, "text/") || params["filename"] != "" || typeParams["name"] != "")
}

func describe(index int, part *message.Entity) Part {
	p := Part{Index: index, ContentID: strings.Trim(part.Header.Get("Content-Id"), "<> ")}
	p.Type, _, _ = part.Header.ContentType()
	name, err := (&mail.AttachmentHeader{Header: part.Header}).Filename()
	if err == nil {
		// Some programs send a whole path, which nobody should save to.
		name = filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	}
	if name == "" || name == "." || name == "/" {
		name = fmt.Sprintf("part-%d", index)
		if p.Type == "message/rfc822" {
			name += ".eml"
		}
	}
	p.Name = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, "\uFFFD"))
	return p
}

// OpenPart finds a part by its index and calls use with its decoded content.
func OpenPart(r io.Reader, index int, use func(Part, io.Reader) error) error {
	entity, err := message.Read(r)
	if entity == nil || (err != nil && !message.IsUnknownCharset(err)) {
		return ErrNoPart
	}
	err = ErrNoPart
	walk(entity, func(i int, part *message.Entity) bool {
		if i == index {
			err = use(describe(i, part), part.Body)
		}
		return i != index
	})
	return err
}

var ErrNoPart = errors.New("no such part")

// Attachment is a file to send.
type Attachment struct {
	Name, Type string
	ContentID  string // optional; without angle brackets
	WriteTo    func(io.Writer) error
}

// Write writes a message in the form that goes over the wire. HTML and Parts
// are not used: the files come from the attachments.
func (m *Message) Write(w io.Writer, attachments []Attachment) error {
	var h mail.Header
	for key, list := range map[string][]*Address{"From": m.From, "Reply-To": m.ReplyTo, "To": m.To, "Cc": m.Cc, "Bcc": m.Bcc} {
		if len(list) > 0 {
			h.SetAddressList(key, list)
		}
	}
	h.SetSubject(m.Subject)
	h.SetDate(m.Date)
	if m.MessageID != "" {
		h.SetMessageID(m.MessageID)
	}
	if n := len(m.References); n > 0 {
		h.SetMsgIDList("In-Reply-To", m.References[n-1:])
		h.SetMsgIDList("References", m.References)
	}
	text := strings.ReplaceAll(strings.ReplaceAll(m.Text, "\r\n", "\n"), "\n", "\r\n")
	if text != "" && !strings.HasSuffix(text, "\r\n") {
		text += "\r\n"
	}
	if len(attachments) == 0 {
		h.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
		h.Set("Content-Transfer-Encoding", "quoted-printable")
		body, err := mail.CreateSingleInlineWriter(w, h)
		if err != nil {
			return err
		}
		return finish(body, func(w io.Writer) error { _, err := io.WriteString(w, text); return err })
	}
	mw, err := mail.CreateWriter(w, h)
	if err != nil {
		return err
	}
	var inline mail.InlineHeader
	inline.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	inline.Set("Content-Transfer-Encoding", "quoted-printable")
	body, err := mw.CreateSingleInline(inline)
	if err != nil {
		return err
	}
	if err := finish(body, func(w io.Writer) error { _, err := io.WriteString(w, text); return err }); err != nil {
		return err
	}
	for _, a := range attachments {
		var h mail.AttachmentHeader
		// Not every type may be base64 inside a message, so what is unusual goes
		// as plain bytes.
		if a.Type == "" || strings.HasPrefix(a.Type, "message/") || strings.HasPrefix(a.Type, "multipart/") {
			a.Type = "application/octet-stream"
		}
		h.SetContentType(a.Type, nil)
		h.SetFilename(a.Name)
		if a.ContentID != "" {
			h.Set("Content-Id", "<"+a.ContentID+">")
		}
		h.Set("Content-Transfer-Encoding", "base64")
		part, err := mw.CreateAttachment(h)
		if err != nil {
			return err
		}
		if err := finish(part, a.WriteTo); err != nil {
			return err
		}
	}
	return mw.Close()
}

func finish(w io.WriteCloser, write func(io.Writer) error) error {
	if err := write(w); err != nil {
		return err
	}
	return w.Close()
}
