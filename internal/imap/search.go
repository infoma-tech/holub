package imap

import (
	"bufio"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"

	"github.com/infoma-tech/interceptor/internal/store"
)

// Search finds words in BODY and TEXT with the full-text index, so it matches
// from the start of words and not in the middle.
func (s *session) Search(kind imapserver.NumKind, criteria *imap.SearchCriteria, options *imap.SearchOptions) (*imap.SearchData, error) {
	if options.ReturnSave {
		s.view.saved = nil // stays so if the search fails
	}
	match, err := s.compile(criteria)
	if err != nil {
		return nil, err
	}
	var found []numbered
	everything := s.view.pick(imap.SeqSet{{Start: 1, Stop: 0}})
	for part := range slices.Chunk(everything, batch) {
		var messages map[int64]store.Message
		if needsMessage(criteria) {
			if messages, err = s.load(part); err != nil {
				return nil, err
			}
		}
		for _, n := range part {
			ok, err := match(&candidate{numbered: n, message: messages[n.id], session: s})
			if err != nil {
				return nil, err
			}
			if ok {
				found = append(found, n)
			}
		}
	}

	data := &imap.SearchData{Count: uint32(len(found))}
	var seqs imap.SeqSet
	var uids imap.UIDSet
	for _, n := range found {
		seqs.AddNum(n.seq)
		uids.AddNum(imap.UID(n.uid))
	}
	number := func(n numbered) uint32 { return n.seq }
	data.All = seqs
	if kind == imapserver.NumKindUID {
		number = func(n numbered) uint32 { return n.uid }
		data.All = uids
	}
	if len(found) > 0 {
		first, last := found[0], found[len(found)-1]
		data.Min, data.Max = number(first), number(last)
		if options.ReturnSave {
			s.view.saved = uids
			if !options.ReturnAll && !options.ReturnCount { // RFC 5182: only what is returned
				s.view.saved = nil
				if options.ReturnMin {
					s.view.saved.AddNum(imap.UID(first.uid))
				}
				if options.ReturnMax {
					s.view.saved.AddNum(imap.UID(last.uid))
				}
			}
		}
	}
	return data, nil
}

// candidate is a message that is being compared with the criteria.
type candidate struct {
	numbered
	message store.Message // empty if the criteria do not need it
	session *session
	header  *message.Header
}

type test func(*candidate) (bool, error)

// needsMessage tells whether criteria ask for more than the view has.
func needsMessage(c *imap.SearchCriteria) bool {
	return !c.Since.IsZero() || !c.Before.IsZero() || !c.SentSince.IsZero() || !c.SentBefore.IsZero() ||
		len(c.Header) > 0 || c.Larger != 0 || c.Smaller != 0 ||
		slices.ContainsFunc(c.Not, func(n imap.SearchCriteria) bool { return needsMessage(&n) }) ||
		slices.ContainsFunc(c.Or, func(o [2]imap.SearchCriteria) bool { return needsMessage(&o[0]) || needsMessage(&o[1]) })
}

// compile turns criteria into one test. The cheap parts come first.
func (s *session) compile(c *imap.SearchCriteria) (test, error) {
	var all []test
	check := func(f func(*candidate) bool) {
		all = append(all, func(c *candidate) (bool, error) { return f(c), nil })
	}
	for _, set := range c.SeqNum {
		in := s.view.matcher(set)
		check(func(c *candidate) bool { return in(c.numbered) })
	}
	for _, set := range c.UID {
		in := s.view.matcher(set)
		check(func(c *candidate) bool { return in(c.numbered) })
	}
	for _, f := range c.Flag {
		check(func(c *candidate) bool { return hasFlag(c.flags, f) })
	}
	for _, f := range c.NotFlag {
		check(func(c *candidate) bool { return !hasFlag(c.flags, f) })
	}
	if !c.Since.IsZero() || !c.Before.IsZero() {
		check(func(m *candidate) bool { return between(m.message.ReceivedAt, c.Since, c.Before) })
	}
	if !c.SentSince.IsZero() || !c.SentBefore.IsZero() {
		all = append(all, func(m *candidate) (bool, error) { return m.sentBetween(c.SentSince, c.SentBefore) })
	}
	if c.Larger != 0 {
		check(func(m *candidate) bool { return m.message.Size > c.Larger })
	}
	if c.Smaller != 0 {
		check(func(m *candidate) bool { return m.message.Size < c.Smaller })
	}
	for i, list := range [][]string{c.Text, c.Body} {
		for _, phrase := range list {
			if phrase == "" {
				continue // contained in everything
			}
			found, err := s.account.Match(background, s.view.mailbox, phrase, i == 0)
			if err != nil {
				return nil, err
			}
			check(func(c *candidate) bool { return found[c.id] })
		}
	}
	for _, h := range c.Header {
		all = append(all, func(c *candidate) (bool, error) { return c.headerContains(h.Key, h.Value) })
	}
	for i := range c.Not {
		inner, err := s.compile(&c.Not[i])
		if err != nil {
			return nil, err
		}
		all = append(all, func(c *candidate) (bool, error) {
			ok, err := inner(c)
			return !ok, err
		})
	}
	for i := range c.Or {
		a, err := s.compile(&c.Or[i][0])
		if err != nil {
			return nil, err
		}
		b, err := s.compile(&c.Or[i][1])
		if err != nil {
			return nil, err
		}
		all = append(all, func(c *candidate) (bool, error) {
			if ok, err := a(c); ok || err != nil {
				return ok, err
			}
			return b(c)
		})
	}
	return func(c *candidate) (bool, error) {
		for _, t := range all {
			if ok, err := t(c); !ok || err != nil {
				return false, err
			}
		}
		return true, nil
	}, nil
}

func hasFlag(flags []string, f imap.Flag) bool {
	return slices.ContainsFunc(flags, func(have string) bool { return strings.EqualFold(have, string(f)) })
}

// between compares dates without time of day, as the standard wants.
func between(t, since, before time.Time) bool {
	day := t.Truncate(24 * time.Hour)
	return (since.IsZero() || !day.Before(since)) && (before.IsZero() || day.Before(before))
}

func (c *candidate) headerContains(key, value string) (bool, error) {
	contains := func(text string) bool {
		return strings.Contains(strings.ToLower(text), strings.ToLower(value))
	}
	// The database has the most common ones.
	switch {
	case strings.EqualFold(key, "Subject") && value != "":
		return contains(c.message.Subject), nil
	case strings.EqualFold(key, "From") && value != "":
		return contains(c.message.Sender), nil
	}
	header, err := c.readHeader()
	if err != nil {
		return false, err
	}
	for fields := header.FieldsByKey(key); fields.Next(); {
		text, err := fields.Text()
		if err != nil {
			text = fields.Value()
		}
		if contains(text) {
			return true, nil
		}
	}
	return false, nil
}

// sentBetween compares the date in the Date header, in the sender's time zone.
// The database only has the moment, which is enough to rule most messages out.
func (c *candidate) sentBetween(since, before time.Time) (bool, error) {
	sent := c.message.SentAt
	const day = 24 * time.Hour
	if sent.IsZero() || !since.IsZero() && sent.Before(since.Add(-day)) || !before.IsZero() && sent.After(before.Add(day)) {
		return false, nil
	}
	header, err := c.readHeader()
	if err != nil {
		return false, err
	}
	h := mail.Header{Header: *header}
	date, err := h.Date()
	if err != nil {
		return false, nil // just destroyed
	}
	y, m, d := date.Date()
	return between(time.Date(y, m, d, 0, 0, 0, 0, time.UTC), since, before), nil
}

// readHeader returns an empty header if the message was just destroyed.
func (c *candidate) readHeader() (*message.Header, error) {
	if c.header != nil {
		return c.header, nil
	}
	c.header = &message.Header{}
	if c.message.Blob == "" {
		return c.header, nil
	}
	f, err := c.session.account.OpenBlob(c.message.Blob)
	if store.IsGone(err) {
		return c.header, nil
	} else if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	c.header.Header, _ = textproto.ReadHeader(bufio.NewReader(f)) // as much as can be read
	return c.header, nil
}
