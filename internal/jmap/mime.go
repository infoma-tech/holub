package jmap

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/quotedprintable"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
)

var errNoBlob = os.ErrNotExist

// part is a node in the MIME tree of a message.
type part struct {
	id       string // "" for multipart
	header   message.Header
	kind     string // such as "text/plain"
	params   map[string]string
	size     int64 // decoded
	children []*part

	text      string // of text parts, in UTF-8
	truncated bool
	broken    bool // the text could not be decoded cleanly
}

const maxDepth = 20 // nobody nests this deep in earnest

// readTree reads a message with the text of its parts. Broken mail is still
// mail, so it reads what it can.
func readTree(r io.Reader) *part {
	b := bufio.NewReader(r)
	h, _ := textproto.ReadHeader(b)
	return readPart(message.Header{Header: h}, b, "", "text/plain", 0, nil)
}

// visit gets the decoded content of the parts that are not multipart.
func readPart(h message.Header, body io.Reader, prefix, kind string, depth int, visit func(*part, io.Reader)) *part {
	p := &part{header: h, kind: kind}
	if h.Has("Content-Type") {
		if t, params, err := h.ContentType(); err == nil && strings.Contains(t, "/") {
			p.kind, p.params = strings.ToLower(t), params
		}
	}
	if strings.HasPrefix(p.kind, "multipart/") && p.params["boundary"] != "" && depth < maxDepth {
		child := "text/plain"
		if p.kind == "multipart/digest" {
			child = "message/rfc822"
		}
		parts := textproto.NewMultipartReader(body, p.params["boundary"])
		for i := 1; i < 1000; i++ {
			next, err := parts.NextPart()
			if err != nil {
				break
			}
			// The parts of the message are 1, 2 and so on, those of 2 are 2.1, 2.2.
			name := strconv.Itoa(i)
			if prefix != "" {
				name = prefix + "." + name
			}
			p.children = append(p.children, readPart(message.Header{Header: next.Header}, next, name, child, depth+1, visit))
		}
		return p
	}
	if p.id = prefix; prefix == "" {
		p.id = "1"
	}
	counted := &counter{r: decode(h.Get("Content-Transfer-Encoding"), body)}
	switch {
	case visit != nil:
		visit(p, counted)
	case strings.HasPrefix(p.kind, "text/"):
		p.readText(counted)
	}
	_, err := io.Copy(io.Discard, counted)
	p.broken = p.broken || err != nil
	p.size = counted.n
	return p
}

const maxText = 4 << 20

func (p *part) readText(r io.Reader) {
	if label := p.params["charset"]; label != "" && !strings.EqualFold(label, "utf-8") && !strings.EqualFold(label, "us-ascii") {
		if decoded, err := charset.Reader(label, r); err == nil {
			r = decoded
		} else {
			p.broken = true
		}
	}
	b, err := io.ReadAll(io.LimitReader(r, maxText+1))
	if p.truncated = len(b) > maxText; p.truncated {
		b = b[:maxText]
	}
	text := strings.ToValidUTF8(string(b), "\uFFFD")
	p.broken = p.broken || err != nil || len(text) != len(b) && !p.truncated
	p.text = strings.ReplaceAll(text, "\r\n", "\n")
}

type counter struct {
	r io.Reader
	n int64
}

func (c *counter) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += int64(n)
	return n, err
}

func decode(encoding string, r io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, &base64Only{r})
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	}
	return r
}

// base64Only drops what does not belong there, as RFC 2045 wants.
type base64Only struct{ r io.Reader }

func (o *base64Only) Read(b []byte) (int, error) {
	for {
		n, err := o.r.Read(b)
		kept := 0
		for _, c := range b[:n] {
			if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/' || c == '=' {
				b[kept] = c
				kept++
			}
		}
		if kept > 0 || err != nil {
			return kept, err
		}
	}
}

// openPart calls use with the decoded content of a part.
func openPart(r io.Reader, partID string, use func(io.Reader) error) error {
	b := bufio.NewReader(r)
	h, _ := textproto.ReadHeader(b)
	err := error(errNoBlob)
	readPart(message.Header{Header: h}, b, "", "text/plain", 0, func(p *part, content io.Reader) {
		if p.id == partID {
			err = use(content)
		}
	})
	return err
}

func (p *part) disposition() (string, string) {
	d, params, _ := p.header.ContentDisposition()
	name := params["filename"]
	if name == "" {
		name = p.params["name"]
	}
	return strings.ToLower(d), name
}

var defaultPartProperties = []string{"partId", "blobId", "size", "name", "type", "charset", "disposition", "cid", "language", "location"}

// object is the EmailBodyPart for a client.
func (p *part) object(blob string, properties []string) (map[string]any, error) {
	if properties == nil {
		properties = defaultPartProperties
	}
	text := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	disposition, name := p.disposition()
	out := map[string]any{}
	for _, key := range properties {
		var v any
		switch key {
		case "partId":
			v = text(p.id)
		case "blobId":
			if p.id != "" {
				v = "P" + blob + "-" + p.id
			}
		case "size":
			v = p.size
		case "name":
			v = text(name)
		case "type":
			v = p.kind
		case "charset":
			if strings.HasPrefix(p.kind, "text/") {
				if v = text(p.params["charset"]); v == nil {
					v = "us-ascii"
				}
			}
		case "disposition":
			v = text(disposition)
		case "cid":
			v = text(strings.Trim(p.header.Get("Content-Id"), "<> "))
		case "language":
			if l := p.header.Get("Content-Language"); l != "" {
				list := []string{}
				for tag := range strings.SplitSeq(l, ",") {
					list = append(list, strings.TrimSpace(tag))
				}
				v = list
			}
		case "location":
			v = text(p.header.Get("Content-Location"))
		case "headers":
			v = allHeaders(p.header)
		case "subParts":
			if p.id == "" {
				continue // added below, also when nobody asked
			}
		default:
			var ok bool
			var err error
			if v, ok, err = headerProperty(p.header, key); err != nil {
				return nil, err
			} else if !ok {
				return nil, fail("invalidArguments", "a body part has no property %q", key)
			}
		}
		out[key] = v
	}
	if p.id == "" {
		list := []any{}
		for _, child := range p.children {
			o, err := child.object(blob, properties)
			if err != nil {
				return nil, err
			}
			list = append(list, o)
		}
		out["subParts"] = list
	}
	return out, nil
}

// bodies sorts the parts into those that make up the text, the HTML and the
// attachments. This is the algorithm of RFC 8621, section 4.1.4.
func (p *part) bodies() (text, html, attachments []*part) {
	var walk func(parts []*part, multipart string, alternative bool, text, html *[]*part)
	walk = func(parts []*part, multipart string, alternative bool, text, html *[]*part) {
		textBefore, htmlBefore := -1, -1
		if text != nil {
			textBefore = len(*text)
		}
		if html != nil {
			htmlBefore = len(*html)
		}
		for i, p := range parts {
			disposition, name := p.disposition()
			media := strings.HasPrefix(p.kind, "image/") || strings.HasPrefix(p.kind, "audio/") || strings.HasPrefix(p.kind, "video/")
			inline := disposition != "attachment" && (p.kind == "text/plain" || p.kind == "text/html" || media) &&
				(i == 0 || multipart != "related" && (media || name == ""))
			switch {
			case p.id == "":
				sub := strings.TrimPrefix(p.kind, "multipart/")
				walk(p.children, sub, alternative || sub == "alternative", text, html)
			case !inline:
				attachments = append(attachments, p)
			case multipart == "alternative" && p.kind == "text/plain":
				if text != nil {
					*text = append(*text, p)
				}
			case multipart == "alternative" && p.kind == "text/html":
				if html != nil {
					*html = append(*html, p)
				}
			case multipart == "alternative":
				attachments = append(attachments, p)
			default:
				if alternative && p.kind == "text/plain" {
					html = nil
				} else if alternative && p.kind == "text/html" {
					text = nil
				}
				if text != nil {
					*text = append(*text, p)
				}
				if html != nil {
					*html = append(*html, p)
				}
				if (text == nil || html == nil) && media {
					attachments = append(attachments, p)
				}
			}
		}
		if multipart == "alternative" && text != nil && html != nil {
			// Only one of the two was found, so it stands for both.
			if textBefore == len(*text) && htmlBefore != len(*html) {
				*text = append(*text, (*html)[htmlBefore:]...)
			} else if htmlBefore == len(*html) && textBefore != len(*text) {
				*html = append(*html, (*text)[textBefore:]...)
			}
		}
	}
	walk([]*part{p}, "mixed", false, &text, &html)
	return text, html, attachments
}

/* ── Headers ── */

type emailAddress struct {
	Name  *string `json:"name"`
	Email string  `json:"email"`
}

func allHeaders(h message.Header) []map[string]string {
	list := []map[string]string{}
	fields := h.Header.Fields()
	for fields.Next() {
		name, value := rawField(fields)
		list = append(list, map[string]string{"name": name, "value": value})
	}
	return list
}

func rawField(fields textproto.HeaderFields) (name, value string) {
	raw, err := fields.Raw()
	if err != nil {
		return fields.Key(), " " + fields.Value()
	}
	name, value, _ = strings.Cut(string(raw), ":")
	return strings.TrimRight(name, " \t"), strings.ToValidUTF8(strings.TrimSuffix(strings.TrimSuffix(value, "\n"), "\r"), "\uFFFD")
}

// headerForms are the names of the convenient properties.
var headerForms = map[string]string{
	"messageId": "header:Message-ID:asMessageIds", "inReplyTo": "header:In-Reply-To:asMessageIds", "references": "header:References:asMessageIds",
	"sender": "header:Sender:asAddresses", "from": "header:From:asAddresses", "to": "header:To:asAddresses", "cc": "header:Cc:asAddresses",
	"bcc": "header:Bcc:asAddresses", "replyTo": "header:Reply-To:asAddresses", "subject": "header:Subject:asText", "sentAt": "header:Date:asDate",
}

type headerForm struct {
	name, form string
	all        bool
}

// parseForm reads a property such as "header:List-Post:asURLs:all".
func parseForm(property string) (f headerForm, ok bool) {
	if long, ok := headerForms[property]; ok {
		property = long
	}
	parts := strings.Split(property, ":")
	if len(parts) < 2 || parts[0] != "header" || parts[1] == "" || strings.ContainsFunc(parts[1], func(r rune) bool { return r <= ' ' || r > '~' }) {
		return f, false
	}
	f.name, f.form, parts = parts[1], "asRaw", parts[2:]
	if len(parts) > 0 && strings.HasPrefix(parts[0], "as") {
		f.form, parts = parts[0], parts[1:]
	}
	if len(parts) > 0 && parts[0] == "all" {
		f.all, parts = true, parts[1:]
	}
	forms := []string{"asRaw", "asText", "asAddresses", "asGroupedAddresses", "asMessageIds", "asDate", "asURLs"}
	return f, len(parts) == 0 && slices.Contains(forms, f.form)
}

// headerProperty returns a header in the form that the property names.
func headerProperty(h message.Header, property string) (v any, ok bool, err error) {
	f, ok := parseForm(property)
	if !ok {
		if strings.HasPrefix(property, "header:") {
			return nil, false, fail("invalidArguments", "%q is not a form of a header", property)
		}
		return nil, false, nil
	}
	all := []any{}
	fields := h.Header.FieldsByKey(f.name)
	for fields.Next() {
		_, raw := rawField(fields)
		// A header with only this field, which is what the parsers take.
		var one mail.Header
		one.Add(f.name, fields.Value())
		all = append(all, formOf(one, f, raw))
	}
	if f.all {
		return all, true, nil
	}
	if len(all) == 0 {
		return nil, true, nil
	}
	return all[len(all)-1], true, nil
}

func formOf(h mail.Header, f headerForm, raw string) any {
	switch f.form {
	case "asText":
		text, err := h.Text(f.name)
		if err != nil && text == "" {
			text = h.Get(f.name)
		}
		return strings.ToValidUTF8(strings.TrimSpace(text), "\uFFFD")
	case "asAddresses":
		return addresses(h, f.name)
	case "asGroupedAddresses":
		// The parser does not tell the names of groups.
		return []any{map[string]any{"name": nil, "addresses": addresses(h, f.name)}}
	case "asMessageIds":
		ids, err := h.MsgIDList(f.name)
		if err != nil || len(ids) == 0 {
			return nil
		}
		return ids
	case "asDate":
		t, err := mailDate(h.Get(f.name))
		if err != nil {
			return nil
		}
		return t.Format(time.RFC3339)
	case "asURLs":
		urls := []string{}
		for piece := range strings.SplitSeq(h.Get(f.name), ",") {
			piece = strings.TrimSpace(piece)
			if strings.HasPrefix(piece, "<") && strings.HasSuffix(piece, ">") {
				urls = append(urls, strings.Join(strings.Fields(piece[1:len(piece)-1]), ""))
			}
		}
		if len(urls) == 0 {
			return nil
		}
		return urls
	}
	return raw
}

func mailDate(value string) (time.Time, error) {
	var h mail.Header
	h.Set("Date", value)
	t, err := h.Date()
	if err == nil && t.IsZero() {
		err = errors.New("no date")
	}
	return t, err
}

func addresses(h mail.Header, name string) []emailAddress {
	out := []emailAddress{}
	list, err := h.AddressList(name)
	if err != nil { // better the text as it is than nothing
		if text, _ := h.Text(name); strings.TrimSpace(text) != "" {
			out = append(out, emailAddress{Email: strings.ToValidUTF8(strings.TrimSpace(text), "\uFFFD")})
		}
		return out
	}
	for _, a := range list {
		e := emailAddress{Email: a.Address}
		if a.Name != "" {
			e.Name = &a.Name
		}
		out = append(out, e)
	}
	return out
}

// setHeader writes a header that a client gave in some form.
func setHeader(h *mail.Header, property string, raw json.RawMessage) error {
	f, ok := parseForm(property)
	if !ok {
		return invalid(property, "there is no such property")
	}
	if strings.HasPrefix(strings.ToLower(f.name), "content-") && strings.HasPrefix(property, "header:") && f.name != "Content-Language" && f.name != "Content-Location" {
		return invalid(property, "use the property of the body part")
	}
	if h.Has(f.name) {
		return invalid(property, "this header is given twice")
	}
	values := []json.RawMessage{raw}
	if f.all {
		values = nil
		if err := json.Unmarshal(raw, &values); err != nil {
			return invalid(property, "%v", err)
		}
		slices.Reverse(values) // a new field goes on top
	}
	for _, value := range values {
		if string(value) == "null" {
			continue
		}
		var one mail.Header
		if err := formTo(&one, f, value); err != nil {
			return invalid(property, "%v", err)
		}
		fields := one.Fields()
		for fields.Next() {
			if strings.ContainsAny(fields.Value(), "\r\n\x00") {
				return invalid(property, "a line break in a header")
			}
			h.Add(f.name, fields.Value())
		}
	}
	return nil
}

func formTo(h *mail.Header, f headerForm, value json.RawMessage) error {
	switch f.form {
	case "asRaw":
		var s string
		if err := json.Unmarshal(value, &s); err != nil {
			return err
		}
		h.Set(f.name, strings.TrimSpace(strings.NewReplacer("\r\n ", " ", "\r\n\t", "\t").Replace(s)))
	case "asText":
		var s string
		if err := json.Unmarshal(value, &s); err != nil {
			return err
		}
		h.SetText(f.name, strings.Map(func(r rune) rune {
			if r < ' ' || r == 0x7f {
				return ' '
			}
			return r
		}, s))
	case "asAddresses", "asGroupedAddresses":
		var list []emailAddress
		if f.form == "asGroupedAddresses" {
			var groups []struct {
				Name      *string        `json:"name"`
				Addresses []emailAddress `json:"addresses"`
			}
			if err := json.Unmarshal(value, &groups); err != nil {
				return err
			}
			for _, g := range groups {
				list = append(list, g.Addresses...)
			}
		} else if err := json.Unmarshal(value, &list); err != nil {
			return err
		}
		var out []*mail.Address
		for _, a := range list {
			if a.Email == "" || strings.ContainsAny(a.Email, "\r\n\x00") {
				return errors.New("an address is empty or has a line break")
			}
			m := &mail.Address{Address: a.Email}
			if a.Name != nil {
				m.Name = strings.Join(strings.Fields(*a.Name), " ")
			}
			out = append(out, m)
		}
		if len(out) > 0 {
			h.SetAddressList(f.name, out)
		}
	case "asMessageIds", "asURLs":
		var list []string
		if err := json.Unmarshal(value, &list); err != nil {
			return err
		}
		for i, s := range list {
			if s == "" || strings.ContainsAny(s, "<> \t\r\n\x00") {
				return errors.New("not an id or address")
			}
			list[i] = "<" + s + ">"
		}
		separator := " "
		if f.form == "asURLs" {
			separator = ", "
		}
		if len(list) > 0 {
			h.Set(f.name, strings.Join(list, separator))
		}
	case "asDate":
		var t time.Time
		if err := json.Unmarshal(value, &t); err != nil {
			return err
		}
		h.SetDate(t)
	}
	return nil
}
