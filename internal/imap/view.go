package imap

import (
	"slices"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"

	"github.com/infoma-tech/interceptor/internal/store"
)

// view is a mailbox as one client knows it. Sequence numbers only make sense
// within a view: they may change only when the client is told so. The view
// follows the account's change log, so sessions share no state.
type view struct {
	mailbox  int64
	readOnly bool
	state    int64    // of the account, up to where the view is current
	entries  []*entry // by UID; the index is the sequence number less one
	byID     map[int64]*entry
	known    []string    // flags that the client was told of
	saved    imap.UIDSet // the last search result with SAVE, "$" in later commands
}

type entry struct {
	id    int64
	uid   uint32
	flags []string // as the client knows them
	now   []string // as they are
	tell  bool     // the client waits for the flags, even if they did not change
	gone  bool     // the client does not know yet
}

var systemFlags = []string{`\Answered`, `\Deleted`, `\Draft`, `\Flagged`, `\Seen`}

func openView(a *store.Account, mailbox int64, readOnly bool) (*view, error) {
	list, state, err := a.Entries(background, mailbox)
	if err != nil {
		return nil, err
	}
	v := &view{mailbox: mailbox, readOnly: readOnly, state: state, byID: map[int64]*entry{}, known: slices.Clone(systemFlags)}
	for _, e := range list {
		v.add(&entry{id: e.ID, uid: e.UID, flags: e.Flags, now: e.Flags})
		v.learn(e.Flags)
	}
	return v, nil
}

func (v *view) add(e *entry) {
	v.entries = append(v.entries, e)
	v.byID[e.id] = e
}

// learn adds flags to the known ones and tells whether any was new.
func (v *view) learn(flags []string) bool {
	learned := false
	for _, f := range flags {
		if !slices.Contains(v.known, f) {
			v.known = append(v.known, f)
			learned = true
		}
	}
	return learned
}

// poll brings the view up to date and tells the client what changed. When
// messages must keep their numbers, those that are gone are told of later.
func (v *view) poll(a *store.Account, w *imapserver.UpdateWriter, allowExpunge bool) error {
	changes, state, err := a.Changes(background, v.state)
	if err != nil {
		return err
	}
	v.state = state
	var added []*entry
	for _, c := range changes {
		e := v.byID[c.ID]
		here := c.Mailbox == v.mailbox
		if e != nil && (!here || e.uid != c.UID) { // destroyed or moved
			e.gone = true
			delete(v.byID, c.ID)
			e = nil
		}
		switch {
		case here && e == nil:
			e = &entry{id: c.ID, uid: c.UID, flags: c.Flags, now: c.Flags}
			v.byID[c.ID] = e
			added = append(added, e)
		case here:
			e.now = c.Flags
		}
	}
	// A message that came back can have a higher UID than those that follow it in
	// the log.
	slices.SortFunc(added, func(a, b *entry) int { return int(int64(a.uid) - int64(b.uid)) })
	v.entries = append(v.entries, added...)

	if allowExpunge {
		kept := v.entries[:0]
		for _, e := range v.entries {
			if !e.gone {
				kept = append(kept, e)
			} else if err := w.WriteExpunge(uint32(len(kept) + 1)); err != nil {
				return err
			}
		}
		clear(v.entries[len(kept):])
		v.entries = kept
	}
	if len(added) > 0 {
		if err := w.WriteNumMessages(uint32(len(v.entries))); err != nil {
			return err
		}
	}

	learned := false
	for _, e := range v.entries {
		learned = v.learn(e.now) || learned
	}
	if learned {
		if err := w.WriteMailboxFlags(toFlags(v.known)); err != nil {
			return err
		}
	}
	for i, e := range v.entries {
		if e.gone || !e.tell && slices.Equal(e.flags, e.now) {
			continue
		}
		e.flags, e.tell = e.now, false
		if err := w.WriteMessageFlags(uint32(i+1), imap.UID(e.uid), toFlags(e.flags)); err != nil {
			return err
		}
	}
	return nil
}

// numbered is an entry with its sequence number.
type numbered struct {
	*entry
	seq uint32
}

// pick returns the entries that a sequence or UID set names.
func (v *view) pick(set imap.NumSet) []numbered {
	contains := v.matcher(set)
	var list []numbered
	for i, e := range v.entries {
		if n := (numbered{e, uint32(i + 1)}); contains(n) {
			list = append(list, n)
		}
	}
	return list
}

// matcher returns a test for being in a set. It gives "*" and "$" their meaning.
func (v *view) matcher(set imap.NumSet) func(numbered) bool {
	switch set := set.(type) {
	case imap.SeqSet:
		var fixed imap.SeqSet
		for _, r := range set {
			from, to := bounds(r.Start, r.Stop, uint32(len(v.entries)))
			fixed.AddRange(from, to)
		}
		return func(n numbered) bool { return fixed.Contains(n.seq) }
	case imap.UIDSet:
		if imap.IsSearchRes(set) {
			return func(n numbered) bool { return v.saved.Contains(imap.UID(n.uid)) }
		}
		var last uint32
		if len(v.entries) > 0 {
			last = v.entries[len(v.entries)-1].uid
		}
		var fixed imap.UIDSet
		for _, r := range set {
			from, to := bounds(uint32(r.Start), uint32(r.Stop), last)
			fixed.AddRange(imap.UID(from), imap.UID(to))
		}
		return func(n numbered) bool { return fixed.Contains(imap.UID(n.uid)) }
	}
	return func(numbered) bool { return false }
}

// bounds replaces "*", which the library gives as 0, by the last number, and
// puts a range in order.
func bounds(from, to, last uint32) (uint32, uint32) {
	last = max(last, 1) // 0 would mean "*" again
	if from == 0 {
		from = last
	}
	if to == 0 {
		to = last
	}
	return min(from, to), max(from, to)
}

func ids(list []numbered) []int64 {
	out := make([]int64, len(list))
	for i, n := range list {
		out[i] = n.id
	}
	return out
}

func toFlags(list []string) []imap.Flag {
	out := make([]imap.Flag, len(list))
	for i, f := range list {
		out[i] = imap.Flag(f)
	}
	return out
}

func fromFlags(list []imap.Flag) []string {
	out := make([]string, len(list))
	for i, f := range list {
		out[i] = string(f)
	}
	return out
}
