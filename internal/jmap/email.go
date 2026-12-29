package jmap

import (
	"bufio"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/textproto"

	"github.com/infoma-tech/holub/internal/store"
)

/* ── Threads ── */

func (s *session) threadGet(args getArgs) (any, error) {
	if args.IDs == nil {
		return nil, fail("requestTooLarge", "say which threads")
	}
	if len(args.IDs) > maxObjects {
		return nil, fail("requestTooLarge", "at most %d objects", maxObjects)
	}
	state, err := s.state()
	if err != nil {
		return nil, err
	}
	var threads []int64
	for _, ref := range args.IDs {
		threads = append(threads, number('t', ref))
	}
	messages, err := s.account.ThreadMessages(s.ctx, threads)
	if err != nil {
		return nil, err
	}
	members := map[int64][]string{}
	for _, m := range messages {
		members[m.Thread] = append(members[m.Thread], id('m', m.ID))
	}
	var list []map[string]any
	var missing []string
	done := map[string]bool{}
	for i, ref := range args.IDs {
		switch ids := members[threads[i]]; {
		case done[ref]:
		case ids == nil:
			missing = append(missing, ref)
		default:
			o, err := choose(map[string]any{"id": ref, "emailIds": ids}, args.Properties)
			if err != nil {
				return nil, err
			}
			list = append(list, o)
		}
		done[ref] = true
	}
	return s.got(state, list, missing), nil
}

func (s *session) threadChanges(args changesArgs) (any, error) {
	exists := map[int64]bool{}
	return s.changed(args, func(e store.LogEntry) (string, bool, bool, error) {
		if e.Mailbox || e.Action == "update" {
			return "", false, false, nil
		}
		if e.Thread == 0 { // from before the log had it
			return "", false, false, fail("cannotCalculateChanges", "")
		}
		if _, ok := exists[e.Thread]; !ok {
			list, err := s.account.ThreadMessages(s.ctx, []int64{e.Thread})
			if err != nil {
				return "", false, false, err
			}
			exists[e.Thread] = len(list) > 0
		}
		// A thread has the id of its first message.
		return id('t', e.Thread), e.Action == "create" && e.Object == e.Thread, exists[e.Thread], nil
	})
}

/* ── Email/get and /changes ── */

type emailGetArgs struct {
	getArgs
	BodyProperties      []string `json:"bodyProperties"`
	FetchTextBodyValues bool     `json:"fetchTextBodyValues"`
	FetchHTMLBodyValues bool     `json:"fetchHTMLBodyValues"`
	FetchAllBodyValues  bool     `json:"fetchAllBodyValues"`
	MaxBodyValueBytes   int      `json:"maxBodyValueBytes"`
}

var defaultEmailProperties = []string{"id", "blobId", "threadId", "mailboxIds", "keywords", "size", "receivedAt", "messageId", "inReplyTo", "references",
	"sender", "from", "to", "cc", "bcc", "replyTo", "subject", "sentAt", "hasAttachment", "preview", "bodyValues", "textBody", "htmlBody", "attachments"}

func (s *session) emailGet(args emailGetArgs) (any, error) {
	if args.IDs == nil {
		return nil, fail("requestTooLarge", "say which messages")
	}
	if len(args.IDs) > maxObjects {
		return nil, fail("requestTooLarge", "at most %d objects", maxObjects)
	}
	if args.Properties == nil {
		args.Properties = defaultEmailProperties
	}
	state, err := s.state()
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, ref := range args.IDs {
		ids = append(ids, number('m', s.known(ref)))
	}
	messages, err := s.account.MessagesByID(s.ctx, ids)
	if err != nil {
		return nil, err
	}
	var list []map[string]any
	var missing []string
	done := map[string]bool{}
	for i, ref := range args.IDs {
		if done[ref] {
			continue
		}
		done[ref] = true
		at := slices.IndexFunc(messages, func(m store.Message) bool { return m.ID == ids[i] })
		if at < 0 {
			missing = append(missing, ref)
			continue
		}
		o, err := s.email(messages[at], args)
		if store.IsGone(err) { // destroyed just now
			missing = append(missing, ref)
			continue
		} else if err != nil {
			return nil, err
		}
		list = append(list, o)
	}
	return s.got(state, list, missing), nil
}

// email reads the raw message only as far as the properties need it: lists of
// messages often come without a body.
func (s *session) email(m store.Message, args emailGetArgs) (map[string]any, error) {
	out := map[string]any{"id": id('m', m.ID)}
	var body, headers []string
	for _, key := range args.Properties {
		switch key {
		case "id":
		case "blobId":
			out[key] = "G" + m.Blob
		case "threadId":
			out[key] = id('t', m.Thread)
		case "mailboxIds":
			out[key] = map[string]bool{id('b', m.Mailbox): true}
		case "keywords":
			out[key] = keywords(m.Flags)
		case "size":
			out[key] = m.Size
		case "receivedAt":
			out[key] = m.ReceivedAt.Format(time.RFC3339)
		case "hasAttachment":
			out[key] = m.Attachments
		case "preview":
			out[key] = m.Preview
		case "bodyStructure", "bodyValues", "textBody", "htmlBody", "attachments":
			body = append(body, key)
		default:
			headers = append(headers, key)
		}
	}
	if len(body)+len(headers) == 0 {
		return out, nil
	}
	f, err := s.account.OpenBlob(m.Blob)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var root *part
	if len(body) > 0 {
		root = readTree(f)
	} else {
		h, _ := textproto.ReadHeader(bufio.NewReader(f))
		root = &part{header: message.Header{Header: h}}
	}
	for _, key := range headers {
		if key == "headers" {
			out[key] = allHeaders(root.header)
			continue
		}
		v, ok, err := headerProperty(root.header, key)
		if err != nil {
			return nil, err
		} else if !ok {
			return nil, fail("invalidArguments", "a message has no property %q", key)
		}
		out[key] = v
	}
	if len(body) == 0 {
		return out, nil
	}
	text, html, attachments := root.bodies()
	parts := map[string][]*part{"textBody": text, "htmlBody": html, "attachments": attachments}
	for _, key := range body {
		switch key {
		case "bodyStructure":
			if out[key], err = root.object(m.Blob, args.BodyProperties); err != nil {
				return nil, err
			}
		case "bodyValues":
			values := map[string]any{}
			add := func(list []*part) {
				for _, p := range list {
					if strings.HasPrefix(p.kind, "text/") {
						values[p.id] = p.value(args.MaxBodyValueBytes)
					}
				}
			}
			if args.FetchTextBodyValues || args.FetchAllBodyValues {
				add(text)
			}
			if args.FetchHTMLBodyValues || args.FetchAllBodyValues {
				add(html)
			}
			if args.FetchAllBodyValues {
				add(attachments)
			}
			out[key] = values
		default:
			objects := []any{}
			for _, p := range parts[key] {
				o, err := p.object(m.Blob, args.BodyProperties)
				if err != nil {
					return nil, err
				}
				objects = append(objects, o)
			}
			out[key] = objects
		}
	}
	return out, nil
}

func (p *part) value(limit int) map[string]any {
	text, truncated := p.text, p.truncated
	if limit > 0 && len(text) > limit {
		text, truncated = strings.ToValidUTF8(text[:limit], ""), true
		if i := strings.LastIndexByte(text, '<'); p.kind == "text/html" && i > strings.LastIndexByte(text, '>') {
			text = text[:i] // not in the middle of a tag
		}
	}
	return map[string]any{"value": text, "isEncodingProblem": p.broken, "isTruncated": truncated}
}

func (s *session) emailChanges(args changesArgs) (any, error) {
	return s.changed(args, func(e store.LogEntry) (string, bool, bool, error) {
		if e.Mailbox {
			return "", false, false, nil
		}
		return id('m', e.Object), e.Action == "create", e.Exists, nil
	})
}

/* ── Keywords ── */

var systemFlags = map[string]string{"$seen": `\Seen`, "$flagged": `\Flagged`, "$answered": `\Answered`, "$draft": `\Draft`}

func keywords(flags []string) map[string]bool {
	out := map[string]bool{}
	for _, f := range flags {
		if name, ok := strings.CutPrefix(f, `\`); !ok {
			out[f] = true
		} else if name != "Deleted" { // means something only in IMAP
			out["$"+strings.ToLower(name)] = true
		}
	}
	return out
}

func flagOf(keyword string) (string, bool) {
	keyword = strings.ToLower(keyword)
	if f, ok := systemFlags[keyword]; ok {
		return f, true
	}
	ok := keyword != "" && len(keyword) < 256 && !strings.ContainsFunc(keyword, func(r rune) bool { return r <= ' ' || r > '~' || strings.ContainsRune(`(){]%*"\`, r) })
	return keyword, ok
}

/* ── Email/query ── */

var sortOptions = []string{"receivedAt", "sentAt", "size", "from", "subject", "hasKeyword"}

var sortColumns = map[string]string{"receivedAt": "received_at", "sentAt": "sent_at", "size": "size", "from": "sender COLLATE NOCASE", "subject": "subject COLLATE NOCASE"}

type emailQueryArgs struct {
	queryArgs
	CollapseThreads bool `json:"collapseThreads"`
}

func (s *session) emailQuery(args emailQueryArgs) (any, error) {
	filter, err := s.filter(args.Filter, 0)
	if err != nil {
		return nil, err
	}
	var order []store.Order
	for _, c := range args.Sort {
		o := store.Order{By: sortColumns[c.Property], Descending: c.descending()}
		if c.Property == "hasKeyword" {
			var ok bool
			if o.Flag, ok = flagOf(c.Keyword); !ok {
				return nil, fail("invalidArguments", "a sort by keyword needs a keyword")
			}
		} else if o.By == "" {
			return nil, fail("unsupportedSort", "%s", c.Property)
		}
		order = append(order, o)
	}
	found, err := s.account.Query(s.ctx, filter, order)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(found))
	threads := map[int64]bool{}
	for _, f := range found {
		if !args.CollapseThreads || !threads[f.Thread] {
			ids = append(ids, id('m', f.ID))
			threads[f.Thread] = true
		}
	}
	result, err := s.page(args.queryArgs, ids)
	if out, ok := result.(map[string]any); ok {
		out["collapseThreads"] = args.CollapseThreads
	}
	return result, err
}

func (s *session) filter(raw json.RawMessage, depth int) (f store.Filter, err error) {
	if len(raw) == 0 || string(raw) == "null" {
		return f, nil
	}
	if depth > 10 {
		return f, fail("unsupportedFilter", "too deep")
	}
	var probe struct {
		Operator   string            `json:"operator"`
		Conditions []json.RawMessage `json:"conditions"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return f, fail("invalidArguments", "%v", err)
	}
	if probe.Operator != "" {
		var list []store.Filter
		for _, c := range probe.Conditions {
			one, err := s.filter(c, depth+1)
			if err != nil {
				return f, err
			}
			list = append(list, one)
		}
		switch probe.Operator {
		case "AND":
			for _, one := range list {
				f.Any = append(f.Any, []store.Filter{one})
			}
		case "OR":
			f.Any = [][]store.Filter{list}
		case "NOT":
			f.Not = list
		default:
			return f, fail("invalidArguments", "no operator %q", probe.Operator)
		}
		return f, nil
	}
	var in struct {
		InMailbox               *string    `json:"inMailbox"`
		InMailboxOtherThan      []string   `json:"inMailboxOtherThan"`
		Before                  *time.Time `json:"before"`
		After                   *time.Time `json:"after"`
		MinSize                 int64      `json:"minSize"`
		MaxSize                 int64      `json:"maxSize"`
		AllInThreadHaveKeyword  *string    `json:"allInThreadHaveKeyword"`
		SomeInThreadHaveKeyword *string    `json:"someInThreadHaveKeyword"`
		NoneInThreadHaveKeyword *string    `json:"noneInThreadHaveKeyword"`
		HasKeyword              *string    `json:"hasKeyword"`
		NotKeyword              *string    `json:"notKeyword"`
		HasAttachment           *bool      `json:"hasAttachment"`
		Text                    string     `json:"text"`
		From                    string     `json:"from"`
		To                      string     `json:"to"`
		Cc                      string     `json:"cc"`
		Subject                 string     `json:"subject"`
		Body                    string     `json:"body"`
	}
	if err := strict(raw, &in); err != nil {
		return f, fail("unsupportedFilter", "%v", err)
	}
	if in.InMailbox != nil {
		if f.Mailbox = number('b', s.known(*in.InMailbox)); f.Mailbox == 0 {
			return f, fail("invalidArguments", "no mailbox %q", *in.InMailbox)
		}
	}
	for _, ref := range in.InMailboxOtherThan {
		f.NotMailboxes = append(f.NotMailboxes, number('b', s.known(ref)))
	}
	if in.Before != nil {
		f.Before = *in.Before
	}
	if in.After != nil {
		f.After = *in.After
	}
	for _, k := range []struct {
		keyword *string
		flag    *string
	}{{in.AllInThreadHaveKeyword, &f.AllInThread}, {in.SomeInThreadHaveKeyword, &f.SomeInThread}, {in.NoneInThreadHaveKeyword, &f.NoneInThread},
		{in.HasKeyword, &f.Flag}, {in.NotKeyword, &f.NotFlag}} {
		if k.keyword == nil {
			continue
		}
		var ok bool
		if *k.flag, ok = flagOf(*k.keyword); !ok {
			return f, fail("invalidArguments", "bad keyword %q", *k.keyword)
		}
	}
	f.MinSize, f.MaxSize, f.Attachments = in.MinSize, in.MaxSize, in.HasAttachment
	f.Text, f.Sender, f.Subject, f.Body = in.Text, in.From, in.Subject, in.Body
	// The index has To and Cc in one column.
	f.Recipients = strings.TrimSpace(in.To + " " + in.Cc)
	return f, nil
}

// snippetGet has no highlighted text to offer, which is allowed. Clients then
// show the preview.
func (s *session) snippetGet(args struct {
	AccountID string          `json:"accountId"`
	Filter    json.RawMessage `json:"filter"`
	EmailIDs  []string        `json:"emailIds"`
}) (any, error) {
	list := []any{}
	for _, ref := range args.EmailIDs {
		list = append(list, map[string]any{"emailId": ref, "subject": nil, "preview": nil})
	}
	return map[string]any{"accountId": s.accountID(), "list": list, "notFound": []string{}}, nil
}
