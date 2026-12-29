package jmap

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"slices"
	"strings"
	"time"

	"crypto/rand"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"

	"github.com/infoma-tech/holub/internal/store"
)

func (s *session) emailSet(args setArgs) (any, error) {
	return s.set(args, s.state, setter{create: s.createEmail, update: s.updateEmail, destroy: s.destroyEmail})
}

func (s *session) destroyEmail(ref string) error {
	list, err := s.account.MessagesByID(s.ctx, []int64{number('m', ref)})
	if err != nil {
		return err
	} else if len(list) == 0 {
		return fail("notFound", "")
	}
	return s.account.Destroy(s.ctx, list[0].Mailbox, []int64{list[0].ID})
}

// updateEmail changes keywords and the mailbox, as a whole or by a patch such as
// {"keywords/$seen": true}.
func (s *session) updateEmail(ref string, patch map[string]json.RawMessage) error {
	return s.account.Modify(s.ctx, number('m', ref), func(mailbox int64, flags []string) (int64, []string, error) {
		words := keywords(flags)
		boxes := map[string]bool{id('b', mailbox): true}
		for key, value := range patch {
			var set *map[string]bool
			name, rest, one := strings.Cut(key, "/")
			switch name {
			case "keywords":
				set = &words
			case "mailboxIds":
				set = &boxes
			default:
				return 0, nil, invalid(key, "only keywords and mailboxIds can change")
			}
			if _, both := patch[name]; one && both {
				return 0, nil, fail("invalidPatch", "%s and a part of it", name)
			}
			if !one {
				*set = map[string]bool{}
				if err := json.Unmarshal(value, set); err != nil {
					return 0, nil, invalid(key, "%v", err)
				}
				continue
			}
			rest = strings.NewReplacer("~1", "/", "~0", "~").Replace(rest)
			switch string(value) {
			case "true":
				(*set)[rest] = true
			case "null":
				delete(*set, rest)
				if name == "keywords" {
					delete(*set, strings.ToLower(rest))
				}
			default:
				return 0, nil, invalid(key, "must be true or null")
			}
		}
		dest, err := s.oneMailbox(boxes)
		if err != nil {
			return 0, nil, err
		}
		updated, err := flagsOf(words)
		if slices.Contains(flags, `\Deleted`) {
			updated = append(updated, `\Deleted`)
		}
		return dest, updated, err
	})
}

func (s *session) oneMailbox(boxes map[string]bool) (int64, error) {
	if len(boxes) == 0 {
		return 0, invalid("mailboxIds", "a message needs a mailbox")
	}
	if len(boxes) > 1 {
		f := fail("tooManyMailboxes", "a message can be in one mailbox only")
		return 0, f
	}
	for ref, in := range boxes {
		n := number('b', s.known(ref))
		if n != 0 && in {
			return n, nil
		}
	}
	return 0, invalid("mailboxIds", "no such mailbox")
}

func flagsOf(words map[string]bool) ([]string, error) {
	var flags []string
	for word, on := range words {
		f, ok := flagOf(word)
		if !ok || !on {
			return nil, invalid("keywords", "bad keyword %q", word)
		}
		flags = append(flags, f)
	}
	return flags, nil
}

// place checks what every new message needs.
func (s *session) place(boxes, words map[string]bool) (mailbox int64, flags []string, err error) {
	if mailbox, err = s.oneMailbox(boxes); err != nil {
		return 0, nil, err
	}
	flags, err = flagsOf(words)
	return mailbox, flags, err
}

func (s *session) add(mailbox int64, flags []string, receivedAt *time.Time, write func(io.Writer) error) (map[string]any, error) {
	if receivedAt == nil {
		now := time.Now()
		receivedAt = &now
	}
	r, w := io.Pipe()
	go func() { _ = w.CloseWithError(write(w)) }()
	m, err := s.account.Add(s.ctx, mailbox, r, flags, *receivedAt)
	_ = r.CloseWithError(io.ErrClosedPipe) // ends the writer if Add stopped early
	if errors.Is(err, store.ErrNoMailbox) {
		return nil, invalid("mailboxIds", "no such mailbox")
	} else if err != nil {
		return nil, err
	}
	return map[string]any{"id": id('m', m.ID), "blobId": "G" + m.Blob, "threadId": id('t', m.Thread), "size": m.Size}, nil
}

/* ── Email/import ── */

type importArgs struct {
	AccountID string                     `json:"accountId"`
	IfInState *string                    `json:"ifInState"`
	Emails    map[string]json.RawMessage `json:"emails"`
}

func (s *session) emailImport(args importArgs) (any, error) {
	out, err := s.set(setArgs{IfInState: args.IfInState, Create: args.Emails}, s.state, setter{create: func(raw json.RawMessage) (map[string]any, error) {
		var in struct {
			BlobID     string          `json:"blobId"`
			MailboxIDs map[string]bool `json:"mailboxIds"`
			Keywords   map[string]bool `json:"keywords"`
			ReceivedAt *time.Time      `json:"receivedAt"`
		}
		if err := strict(raw, &in); err != nil {
			return nil, fail("invalidProperties", "%v", err)
		}
		mailbox, flags, err := s.place(in.MailboxIDs, in.Keywords)
		if err != nil {
			return nil, err
		}
		var object map[string]any
		err = s.openBlob(in.BlobID, func(content io.Reader) error {
			object, err = s.add(mailbox, flags, in.ReceivedAt, func(w io.Writer) error { _, err := io.Copy(w, content); return err })
			return err
		})
		if store.IsGone(err) {
			return nil, invalid("blobId", "no such file")
		}
		return object, err
	}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"accountId": out.AccountID, "oldState": out.OldState, "newState": out.NewState, "created": out.Created, "notCreated": out.NotCreated}, nil
}

/* ── Email/set: create ── */

// newPart is an EmailBodyPart that a client wants written.
type newPart struct {
	PartID      *string   `json:"partId"`
	BlobID      *string   `json:"blobId"`
	Size        *int64    `json:"size"` // ignored
	Name        *string   `json:"name"`
	Type        string    `json:"type"`
	Charset     *string   `json:"charset"`
	Disposition *string   `json:"disposition"`
	CID         *string   `json:"cid"`
	Language    []string  `json:"language"`
	Location    *string   `json:"location"`
	SubParts    []newPart `json:"subParts"`

	headers map[string]json.RawMessage
	content func(io.Writer) error
}

func (p *newPart) UnmarshalJSON(b []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return err
	}
	headers := map[string]json.RawMessage{}
	for key, value := range fields {
		if strings.HasPrefix(key, "header:") {
			headers[key] = value
			delete(fields, key)
		}
	}
	rest, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	type plain newPart
	if err := strict(rest, (*plain)(p)); err != nil {
		return err
	}
	p.headers = headers
	return nil
}

type bodyValue struct {
	Value             string `json:"value"`
	IsEncodingProblem bool   `json:"isEncodingProblem"`
	IsTruncated       bool   `json:"isTruncated"`
}

func (s *session) createEmail(raw json.RawMessage) (map[string]any, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fail("invalidProperties", "%v", err)
	}
	var in struct {
		mailboxIDs, keywords    map[string]bool
		receivedAt              *time.Time
		values                  map[string]bodyValue
		structure               *newPart
		text, html, attachments []newPart
	}
	var h mail.Header
	names := make([]string, 0, len(fields))
	for key := range fields {
		names = append(names, key)
	}
	slices.Sort(names)
	for _, key := range names {
		value := fields[key]
		var err error
		switch key {
		case "mailboxIds":
			err = json.Unmarshal(value, &in.mailboxIDs)
		case "keywords":
			err = json.Unmarshal(value, &in.keywords)
		case "receivedAt":
			err = json.Unmarshal(value, &in.receivedAt)
		case "bodyValues":
			err = json.Unmarshal(value, &in.values)
		case "bodyStructure":
			err = json.Unmarshal(value, &in.structure)
		case "textBody":
			err = json.Unmarshal(value, &in.text)
		case "htmlBody":
			err = json.Unmarshal(value, &in.html)
		case "attachments":
			err = json.Unmarshal(value, &in.attachments)
		default:
			if err := setHeader(&h, key, value); err != nil {
				return nil, err
			}
		}
		if err != nil {
			return nil, invalid(key, "%v", err)
		}
	}
	mailbox, flags, err := s.place(in.mailboxIDs, in.keywords)
	if err != nil {
		return nil, err
	}

	root := in.structure
	if root == nil {
		if len(in.text) > 1 || len(in.text) == 1 && in.text[0].Type != "text/plain" && in.text[0].Type != "" {
			return nil, invalid("textBody", "one part of type text/plain")
		}
		if len(in.html) > 1 || len(in.html) == 1 && in.html[0].Type != "text/html" && in.html[0].Type != "" {
			return nil, invalid("htmlBody", "one part of type text/html")
		}
		root = assemble(in.text, in.html, in.attachments)
	} else if in.text != nil || in.html != nil || in.attachments != nil {
		return nil, invalid("bodyStructure", "together with textBody, htmlBody or attachments")
	}
	var missing []string
	if err := s.prepare(root, in.values, &missing); err != nil {
		return nil, err
	}
	if missing != nil {
		return nil, fail("blobNotFound", "%s", strings.Join(missing, ", "))
	}

	// With these the message can also be sent as it is.
	if !h.Has("Message-Id") {
		h.SetMessageID(strings.ToLower(rand.Text()) + "@" + s.h.Submission.Hostname)
	}
	if !h.Has("Date") {
		h.SetDate(time.Now())
	}
	if !h.Has("From") {
		h.SetAddressList("From", []*mail.Address{{Name: s.user.Name, Address: s.user.Address}})
	}
	h.Set("Mime-Version", "1.0")
	if err := root.fill(&h); err != nil {
		return nil, err
	}
	return s.add(mailbox, flags, in.receivedAt, func(w io.Writer) error {
		out, err := message.CreateWriter(w, h.Header)
		if err != nil {
			return err
		}
		return root.write(out)
	})
}

// assemble puts text, HTML and files into the usual structure.
func assemble(text, html, files []newPart) *newPart {
	for i := range text {
		text[i].Type = "text/plain"
	}
	for i := range html {
		html[i].Type = "text/html"
	}
	var pictures, attachments []newPart
	for _, f := range files {
		if len(html) > 0 && f.CID != nil && f.Disposition != nil && *f.Disposition == "inline" {
			pictures = append(pictures, f)
			continue
		}
		if f.Disposition == nil {
			d := "attachment"
			f.Disposition = &d
		}
		attachments = append(attachments, f)
	}
	wrap := func(kind string, parts []newPart) []newPart {
		if len(parts) < 2 {
			return parts
		}
		return []newPart{{Type: "multipart/" + kind, SubParts: parts}}
	}
	body := wrap("alternative", slices.Concat(text, wrap("related", slices.Concat(html, pictures))))
	all := wrap("mixed", slices.Concat(body, attachments))
	if len(all) == 0 {
		return &newPart{Type: "text/plain", content: func(io.Writer) error { return nil }}
	}
	return &all[0]
}

// prepare finds the content of every part before anything is written.
func (s *session) prepare(p *newPart, values map[string]bodyValue, missing *[]string) error {
	if strings.HasPrefix(p.Type, "multipart/") {
		if p.PartID != nil || p.BlobID != nil || len(p.SubParts) == 0 {
			return invalid("bodyStructure", "a multipart has subParts and nothing else")
		}
		for i := range p.SubParts {
			if err := s.prepare(&p.SubParts[i], values, missing); err != nil {
				return err
			}
		}
		return nil
	}
	switch {
	case p.content != nil:
	case len(p.SubParts) > 0 || (p.PartID == nil) == (p.BlobID == nil):
		return invalid("bodyStructure", "a part has either a partId or a blobId")
	case p.PartID != nil:
		v, ok := values[*p.PartID]
		if !ok || v.IsEncodingProblem || v.IsTruncated || !strings.HasPrefix(p.Type, "text/") && p.Type != "" || p.Charset != nil {
			return invalid("bodyValues", "no usable text for part %q", *p.PartID)
		}
		if p.Type == "" {
			p.Type = "text/plain"
		}
		utf8 := "utf-8"
		p.Charset = &utf8
		text := strings.ReplaceAll(strings.ReplaceAll(v.Value, "\r\n", "\n"), "\n", "\r\n")
		if text != "" && !strings.HasSuffix(text, "\r\n") {
			text += "\r\n"
		}
		p.content = func(w io.Writer) error { _, err := io.WriteString(w, text); return err }
	default:
		blob := *p.BlobID
		if err := s.openBlob(blob, func(io.Reader) error { return nil }); store.IsGone(err) {
			*missing = append(*missing, blob)
			return nil
		} else if err != nil {
			return err
		}
		p.content = func(w io.Writer) error {
			return s.openBlob(blob, func(r io.Reader) error { _, err := io.Copy(w, r); return err })
		}
	}
	return nil
}

// fill writes the headers that describe a part.
func (p *newPart) fill(h *mail.Header) error {
	kind := strings.ToLower(p.Type)
	if t, _, err := mime.ParseMediaType(kind); err != nil || t != kind || !strings.Contains(kind, "/") {
		if kind != "" {
			return invalid("type", "%q is not a type", p.Type)
		}
		kind = "application/octet-stream"
	}
	for key, value := range p.headers {
		if err := setHeader(h, key, value); err != nil {
			return err
		}
	}
	for _, v := range []*string{p.Name, p.Charset, p.Disposition, p.CID, p.Location} {
		if v != nil && strings.ContainsAny(*v, "\r\n\x00") {
			return fail("invalidProperties", "a line break in a header")
		}
	}
	if strings.HasPrefix(kind, "multipart/") {
		h.SetContentType(kind, nil) // the writer adds the boundary
		return nil
	}
	// These types may not be encoded, and nobody promises that they are free of
	// 8-bit text. As a plain file they arrive unharmed.
	if strings.HasPrefix(kind, "message/") {
		kind = "application/octet-stream"
	}
	params := map[string]string{}
	if p.Charset != nil {
		params["charset"] = *p.Charset
	}
	h.SetContentType(kind, params)
	encoding := "base64"
	if strings.HasPrefix(kind, "text/") && p.PartID != nil || p.BlobID == nil {
		encoding = "quoted-printable"
	}
	h.Set("Content-Transfer-Encoding", encoding)
	if p.Disposition != nil || p.Name != nil {
		disposition := "attachment"
		if p.Disposition != nil {
			disposition = *p.Disposition
		}
		if disposition != "inline" && disposition != "attachment" {
			return invalid("disposition", "inline or attachment")
		}
		params := map[string]string{}
		if p.Name != nil {
			params["filename"] = *p.Name
		}
		h.SetContentDisposition(disposition, params)
	}
	if p.CID != nil {
		h.Set("Content-Id", "<"+strings.Trim(*p.CID, "<>")+">")
	}
	if len(p.Language) > 0 {
		h.Set("Content-Language", strings.Join(p.Language, ", "))
	}
	if p.Location != nil {
		h.Set("Content-Location", *p.Location)
	}
	return nil
}

func (p *newPart) write(w *message.Writer) error {
	if p.content != nil {
		if err := p.content(w); err != nil {
			return err
		}
		return w.Close()
	}
	for i := range p.SubParts {
		var h mail.Header
		if err := p.SubParts[i].fill(&h); err != nil {
			return err
		}
		part, err := w.CreatePart(h.Header)
		if err != nil {
			return err
		}
		if err := p.SubParts[i].write(part); err != nil {
			return err
		}
	}
	return w.Close()
}
