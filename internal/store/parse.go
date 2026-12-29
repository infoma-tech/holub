package store

import (
	"io"
	"strings"
	"time"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // decodes other charsets than UTF-8
	"github.com/emersion/go-message/mail"
	"golang.org/x/net/html"
)

// maxText is how much text of a message is searchable, in bytes.
const maxText = 1 << 20

// info is what the database keeps of a message besides the raw form.
type info struct {
	messageID  string
	references []string // Message-IDs this message replies to
	subject    string
	sender     string
	recipients string
	date       time.Time
	text       string
}

// parse reads as much as it can. Broken mail is still mail, so a part that
// cannot be read is left out and never an error.
func parse(raw io.Reader) info {
	entity, err := message.Read(raw)
	if entity == nil || (err != nil && !message.IsUnknownCharset(err)) {
		return info{}
	}
	h := mail.Header{Header: entity.Header}
	in := info{
		subject:    clean(headerText(h, "Subject")),
		sender:     clean(headerText(h, "From")),
		recipients: clean(strings.Join(nonEmpty(headerText(h, "To"), headerText(h, "Cc")), ", ")),
	}
	in.messageID, _ = h.MessageID()
	in.date, _ = h.Date()
	for _, key := range []string{"References", "In-Reply-To"} {
		ids, _ := h.MsgIDList(key)
		in.references = append(in.references, ids...)
	}

	var plain, rich strings.Builder
	_ = entity.Walk(func(_ []int, part *message.Entity, err error) error {
		if err != nil && !message.IsUnknownCharset(err) {
			return err
		}
		if d, _, _ := part.Header.ContentDisposition(); d == "attachment" {
			return nil
		}
		switch t, _, _ := part.Header.ContentType(); t {
		case "text/plain":
			appendText(&plain, part.Body)
		case "text/html":
			appendHTML(&rich, part.Body)
		}
		return nil
	})
	in.text = clean(plain.String())
	if strings.TrimSpace(in.text) == "" {
		in.text = clean(rich.String())
	}
	return in
}

func headerText(h mail.Header, key string) string {
	text, err := h.Text(key)
	if err != nil {
		return h.Get(key)
	}
	return text
}

func nonEmpty(list ...string) []string {
	var out []string
	for _, s := range list {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// clean makes text safe for the database and for display on one line or many.
func clean(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "")
}

func appendText(b *strings.Builder, r io.Reader) {
	_, _ = io.Copy(b, io.LimitReader(r, int64(max(0, maxText-b.Len()))))
	b.WriteByte('\n')
}

// appendHTML adds the visible text of an HTML document.
func appendHTML(b *strings.Builder, r io.Reader) {
	z := html.NewTokenizer(io.LimitReader(r, 4*maxText))
	hidden := ""
	for b.Len() < maxText {
		switch z.Next() {
		case html.ErrorToken:
			return
		case html.StartTagToken:
			if name, _ := z.TagName(); hidden == "" && (string(name) == "style" || string(name) == "script") {
				hidden = string(name)
			}
			b.WriteByte(' ')
		case html.EndTagToken:
			if name, _ := z.TagName(); string(name) == hidden {
				hidden = ""
			}
		case html.TextToken:
			if hidden == "" {
				b.Write(z.Text())
			}
		}
	}
}
