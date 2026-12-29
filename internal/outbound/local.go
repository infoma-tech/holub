package outbound

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/mail"
	"os"
	"strings"
	"time"

	"github.com/infoma-tech/interceptor/internal/store"
)

// deliverHere puts a message into accounts of this server. Going through the
// public address would often fail behind NAT.
func (q *Queue) deliverHere(ctx context.Context, d store.Delivery, f *os.File) []error {
	results := make([]error, len(d.Recipients))
	for i, r := range d.Recipients {
		id, err := q.Store.Lookup(ctx, r.Address)
		if errors.Is(err, store.ErrNoAddress) || errors.Is(err, store.ErrNoDomain) {
			results[i] = permanentError{err}
			continue
		} else if err != nil {
			results[i] = err
			continue
		}
		raw := io.MultiReader(strings.NewReader("Return-Path: <"+d.Sender+">\r\n"), io.NewSectionReader(f, 0, 1<<62))
		results[i] = deliverTo(ctx, q.Store, id, raw)
	}
	return results
}

func deliverTo(ctx context.Context, st *store.Store, id int64, raw io.Reader) error {
	account, release, err := st.Account(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	return account.Deliver(ctx, store.Inbox, raw, time.Now())
}

type failure struct {
	recipient string
	err       error
}

// bounce tells the sender, who has an account here, what was not delivered. The
// format is that of RFC 3464.
func (q *Queue) bounce(ctx context.Context, account *store.Account, d store.Delivery, failed []failure) error {
	f, err := account.OpenBlob(d.Blob)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	var subject, messageID string
	original, err := mail.ReadMessage(f)
	if err == nil {
		subject, messageID = original.Header.Get("Subject"), original.Header.Get("Message-Id")
	}
	if text, err := new(mime.WordDecoder).DecodeHeader(subject); err == nil {
		subject = oneLine(text)
	}

	id := strings.ToLower(rand.Text())
	host := q.Sender.Hostname
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\r\n", args...) }
	line("Return-Path: <>")
	line("From: Mail server <postmaster@%s>", host)
	line("To: <%s>", d.Sender)
	line("Subject: %s", mime.QEncoding.Encode("utf-8", "Not delivered: "+subject))
	line("Date: %s", time.Now().Format(time.RFC1123Z))
	line("Message-ID: <%s@%s>", id, host)
	if messageID != "" { // puts it into the thread of the message
		line("In-Reply-To: %s", oneLine(messageID))
		line("References: %s", oneLine(messageID))
	}
	line("Auto-Submitted: auto-replied")
	line("MIME-Version: 1.0")
	line("Content-Type: multipart/report; report-type=delivery-status; boundary=%s", id)
	line("")
	line("--%s", id)
	line("Content-Type: text/plain; charset=utf-8")
	line("Content-Transfer-Encoding: 8bit")
	line("")
	line("Your message was not delivered to:")
	for _, f := range failed {
		line("")
		line("%s", f.recipient)
		line("    %s", oneLine(f.err.Error()))
	}
	line("")
	line("--%s", id)
	line("Content-Type: message/delivery-status")
	line("")
	line("Reporting-MTA: dns; %s", host)
	line("Arrival-Date: %s", d.CreatedAt.Format(time.RFC1123Z))
	for _, f := range failed {
		line("")
		line("Final-Recipient: rfc822; %s", f.recipient)
		line("Action: failed")
		line("Status: 5.0.0")
		line("Diagnostic-Code: x-interceptor; %s", oneLine(f.err.Error()))
	}
	line("")
	line("--%s", id)
	line("Content-Type: text/rfc822-headers")
	line("")
	line("Message-ID: %s", oneLine(messageID))
	line("Subject: %s", mime.QEncoding.Encode("utf-8", subject))
	line("")
	line("--%s--", id)
	return account.Deliver(ctx, store.Inbox, strings.NewReader(b.String()), time.Now())
}

// oneLine keeps text of other servers from adding lines to a message.
func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f }), " ")
}
