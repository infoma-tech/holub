package imap

import (
	"bufio"
	"io"
	"os"
	"slices"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-message/textproto"

	"github.com/infoma-tech/interceptor/internal/store"
)

// batch is how many messages are loaded from the database at a time.
const batch = 500

func (s *session) Fetch(w *imapserver.FetchWriter, set imap.NumSet, options *imap.FetchOptions) error {
	list := s.view.pick(set)
	if marksSeen(options) && !s.view.readOnly {
		seen := []string{`\Seen`}
		var unseen []numbered
		for _, n := range list {
			if !slices.Contains(n.now, `\Seen`) {
				unseen = append(unseen, n)
			}
		}
		if err := s.account.UpdateFlags(background, s.view.mailbox, ids(unseen), store.AddFlags, seen); err != nil {
			return err
		}
		if options.Flags { // else the poll that follows tells the client
			for _, n := range unseen {
				n.flags = store.MergeFlags(n.flags, store.AddFlags, seen)
			}
		}
	}
	for part := range slices.Chunk(list, batch) {
		messages, err := s.load(part)
		if err != nil {
			return err
		}
		for _, n := range part {
			m, ok := messages[n.id]
			if !ok {
				continue // just destroyed; the client learns that later
			}
			if err := s.fetchOne(w, n, m, options); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *session) load(list []numbered) (map[int64]store.Message, error) {
	messages, err := s.account.MessagesByID(background, ids(list))
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]store.Message, len(messages))
	for _, m := range messages {
		byID[m.ID] = m
	}
	return byID, nil
}

func marksSeen(options *imap.FetchOptions) bool {
	return slices.ContainsFunc(options.BodySection, func(b *imap.FetchItemBodySection) bool { return !b.Peek }) ||
		slices.ContainsFunc(options.BinarySection, func(b *imap.FetchItemBinarySection) bool { return !b.Peek })
}

func (s *session) fetchOne(out *imapserver.FetchWriter, n numbered, m store.Message, options *imap.FetchOptions) error {
	var raw *os.File
	if options.Envelope || options.BodyStructure != nil || len(options.BodySection)+len(options.BinarySection)+len(options.BinarySectionSize) > 0 {
		f, err := s.account.OpenBlob(m.Blob)
		if store.IsGone(err) {
			return nil
		} else if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		raw = f
	}
	content := func() io.Reader { return io.NewSectionReader(raw, 0, m.Size) }

	w := out.CreateMessage(n.seq)
	w.WriteUID(imap.UID(n.uid))
	if options.Flags {
		w.WriteFlags(toFlags(n.flags))
	}
	if options.InternalDate {
		w.WriteInternalDate(m.ReceivedAt)
	}
	if options.RFC822Size {
		w.WriteRFC822Size(m.Size)
	}
	if options.Envelope {
		header, _ := textproto.ReadHeader(bufio.NewReader(content())) // as much as can be read
		w.WriteEnvelope(imapserver.ExtractEnvelope(header))
	}
	if options.BodyStructure != nil {
		w.WriteBodyStructure(imapserver.ExtractBodyStructure(content()))
	}
	for _, section := range options.BodySection {
		if len(section.Part) == 0 && section.Specifier == imap.PartSpecifierNone { // the whole message
			from, size := int64(0), m.Size
			if p := section.Partial; p != nil {
				from = min(p.Offset, m.Size)
				if size = m.Size - from; p.Size >= 0 {
					size = min(size, p.Size)
				}
			}
			if err := write(w.WriteBodySection(section, size), io.NewSectionReader(raw, from, size)); err != nil {
				return err
			}
			continue
		}
		b := imapserver.ExtractBodySection(content(), section)
		if err := writeBytes(w.WriteBodySection(section, int64(len(b))), b); err != nil {
			return err
		}
	}
	for _, section := range options.BinarySection {
		b := imapserver.ExtractBinarySection(content(), section)
		if err := writeBytes(w.WriteBinarySection(section, int64(len(b))), b); err != nil {
			return err
		}
	}
	for _, section := range options.BinarySectionSize {
		w.WriteBinarySectionSize(section, imapserver.ExtractBinarySectionSize(content(), section))
	}
	return w.Close()
}

func write(w io.WriteCloser, r io.Reader) error {
	_, err := io.Copy(w, r)
	if closeErr := w.Close(); err == nil {
		err = closeErr
	}
	return err
}

func writeBytes(w io.WriteCloser, b []byte) error {
	_, err := w.Write(b)
	if closeErr := w.Close(); err == nil {
		err = closeErr
	}
	return err
}
