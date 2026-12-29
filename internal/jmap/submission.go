package jmap

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	gosmtp "github.com/emersion/go-smtp"

	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"

	"github.com/infoma-tech/holub/internal/smtp"
	"github.com/infoma-tech/holub/internal/store"
)

/* ── Identities: one for each address, managed by the administrator ── */

func (s *session) identities() (list []map[string]any, state string) {
	for _, address := range s.user.Addresses {
		list = append(list, map[string]any{"id": "i" + hash(address), "name": s.user.Name, "email": address, "replyTo": nil, "bcc": nil,
			"textSignature": "", "htmlSignature": "", "mayDelete": false})
	}
	return list, hash(list)
}

func (s *session) identityGet(args getArgs) (any, error) {
	list, state := s.identities()
	return s.pick(state, list, args)
}

func (s *session) identityChanges(args changesArgs) (any, error) {
	_, state := s.identities()
	return s.unchanged(args, state)
}

// unchanged answers a /changes for objects that have no change log.
func (s *session) unchanged(args changesArgs, state string) (any, error) {
	if args.SinceState != state {
		return nil, fail("cannotCalculateChanges", "")
	}
	return changes{AccountID: s.accountID(), OldState: args.SinceState, NewState: args.SinceState, Created: []string{}, Updated: []string{}, Destroyed: []string{}}, nil
}

func (s *session) identitySet(args setArgs) (any, error) {
	refuse := fail("forbidden", "an administrator manages the addresses")
	return s.set(args, func() (string, error) { _, state := s.identities(); return state, nil }, setter{
		create:  func(json.RawMessage) (map[string]any, error) { return nil, refuse },
		update:  func(string, map[string]json.RawMessage) error { return refuse },
		destroy: func(string) error { return refuse },
	})
}

/* ── Submissions: the queue takes them at once, so there is nothing to keep ── */

func (s *session) submissionGet(args getArgs) (any, error) { return s.got("0", nil, args.IDs), nil }

func (s *session) submissionQuery(args queryArgs) (any, error) { return s.page(args, nil) }

func (s *session) submissionChanges(args changesArgs) (any, error) {
	return s.unchanged(args, "0")
}

type submissionSetArgs struct {
	setArgs
	OnSuccessUpdateEmail  map[string]map[string]json.RawMessage `json:"onSuccessUpdateEmail"`
	OnSuccessDestroyEmail []string                              `json:"onSuccessDestroyEmail"`
}

func (s *session) submissionSet(args submissionSetArgs) (any, error) {
	emails := map[string]string{} // by the id of the submission
	out, err := s.set(args.setArgs, func() (string, error) { return "0", nil }, setter{
		create: func(raw json.RawMessage) (map[string]any, error) {
			email, object, err := s.submit(raw)
			if err == nil {
				emails[object["id"].(string)] = email
			}
			return object, err
		},
		update:  func(string, map[string]json.RawMessage) error { return fail("cannotUnsend", "it is on its way") },
		destroy: func(string) error { return fail("notFound", "") },
	})
	if err != nil {
		return nil, err
	}
	next := setArgs{AccountID: args.AccountID, Update: map[string]map[string]json.RawMessage{}}
	for ref, patch := range args.OnSuccessUpdateEmail {
		if email, ok := emails[s.known(ref)]; ok {
			next.Update[email] = patch
		}
	}
	for _, ref := range args.OnSuccessDestroyEmail {
		if email, ok := emails[s.known(ref)]; ok {
			next.Destroy = append(next.Destroy, email)
		}
	}
	if len(next.Update)+len(next.Destroy) == 0 {
		return out, nil
	}
	changed, err := s.emailSet(next)
	if err != nil {
		return nil, err
	}
	return more{out, "Email/set", changed}, nil
}

type smtpAddress struct {
	Email      string             `json:"email"`
	Parameters map[string]*string `json:"parameters"`
}

func (s *session) submit(raw json.RawMessage) (email string, object map[string]any, err error) {
	var in struct {
		IdentityID string `json:"identityId"`
		EmailID    string `json:"emailId"`
		Envelope   *struct {
			MailFrom smtpAddress   `json:"mailFrom"`
			RcptTo   []smtpAddress `json:"rcptTo"`
		} `json:"envelope"`
	}
	if err := strict(raw, &in); err != nil {
		return "", nil, fail("invalidProperties", "%v", err)
	}
	identities, _ := s.identities()
	i := slices.IndexFunc(identities, func(o map[string]any) bool { return o["id"] == in.IdentityID })
	if i < 0 {
		return "", nil, invalid("identityId", "no such identity")
	}
	email = s.known(in.EmailID)
	list, err := s.account.MessagesByID(s.ctx, []int64{number('m', email)})
	if err != nil {
		return "", nil, err
	} else if len(list) == 0 {
		return "", nil, invalid("emailId", "no such message")
	}
	f, err := s.account.OpenBlob(list[0].Blob)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = f.Close() }()

	out := smtp.Mail{Account: s.user.ID, Sender: identities[i]["email"].(string), Stored: true}
	var recipients []string
	if in.Envelope != nil {
		if out.Sender = in.Envelope.MailFrom.Email; !slices.Contains(s.user.Addresses, strings.ToLower(out.Sender)) {
			return "", nil, fail("forbiddenMailFrom", "%s is not your address", out.Sender)
		}
		for _, r := range in.Envelope.RcptTo {
			recipients = append(recipients, r.Email)
		}
	} else {
		raw, err := textproto.ReadHeader(bufio.NewReader(f))
		if err != nil {
			return "", nil, fail("invalidEmail", "%v", err)
		}
		var h mail.Header
		h.Header.Header = raw
		for _, key := range []string{"To", "Cc", "Bcc"} {
			list, err := h.AddressList(key)
			if err != nil {
				return "", nil, fail("invalidEmail", "%s: %v", key, err)
			}
			for _, a := range list {
				recipients = append(recipients, a.Address)
			}
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", nil, err
		}
	}
	wrong := fail("invalidRecipients", "no mail can go there")
	for _, r := range recipients {
		to, err := s.h.Submission.CheckRecipient(r)
		if refused, ok := errors.AsType[*gosmtp.SMTPError](err); ok && refused.Code >= 500 {
			wrong.Recipients = append(wrong.Recipients, r)
		} else if err != nil {
			return "", nil, err
		} else if !slices.Contains(out.Recipients, to) {
			out.Recipients = append(out.Recipients, to)
		}
	}
	if len(wrong.Recipients) > 0 {
		return "", nil, wrong
	} else if len(out.Recipients) == 0 {
		return "", nil, fail("noRecipients", "")
	}
	err = s.h.Submission.Submit(out, func(w io.Writer) error { _, err := io.Copy(w, f); return err })
	if refused, ok := errors.AsType[*gosmtp.SMTPError](err); ok {
		switch {
		case refused.Code == 552:
			return "", nil, fail("tooLarge", "%s", refused.Message)
		case refused.EnhancedCode == gosmtp.EnhancedCode{5, 7, 1}:
			return "", nil, fail("forbiddenFrom", "%s", refused.Message)
		case refused.Code >= 500:
			return "", nil, fail("invalidEmail", "%s", refused.Message)
		}
	}
	if err != nil {
		return "", nil, err
	}
	return email, map[string]any{"id": "s" + strings.ToLower(rand.Text()), "undoStatus": "final", "sendAt": time.Now().UTC().Format(time.RFC3339), "threadId": id('t', list[0].Thread)}, nil
}

/* ── Push ── */

// events tells the client about new states, over the connection that it keeps
// open.
func (s *session) events(w http.ResponseWriter, r *http.Request) error {
	kinds := []string{}
	for _, kind := range []string{"Email", "Mailbox", "Thread"} {
		if types := r.FormValue("types"); types == "" || types == "*" || slices.Contains(strings.Split(types, ","), kind) {
			kinds = append(kinds, kind)
		}
	}
	ping, _ := strconv.Atoi(r.FormValue("ping"))
	if ping != 0 {
		ping = min(max(ping, 30), 300)
	}
	changed, stop := s.account.Watch()
	defer stop()
	control := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	send := func(format string, args ...any) bool {
		// A write to a client that is gone must not block for long.
		_ = control.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, err := fmt.Fprintf(w, format, args...)
		return err == nil && control.Flush() == nil
	}
	interval := 30 * time.Second // also finds clients that are gone
	if ping != 0 {
		interval = time.Duration(ping) * time.Second
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	last := r.Header.Get("Last-Event-ID")
	if last == "" {
		var err error
		if last, err = s.state(); err != nil {
			return err
		}
	}
	if !send(": hello\n\n") {
		return nil
	}
	for {
		state, err := s.state()
		if err != nil {
			return err
		}
		if state != last {
			last = state
			states := map[string]string{}
			for _, kind := range kinds {
				states[kind] = state
			}
			b, err := json.Marshal(map[string]any{"@type": "StateChange", "changed": map[string]any{s.accountID(): states}})
			if err != nil {
				return err
			}
			if len(kinds) > 0 && !send("id: %s\nevent: state\ndata: %s\n\n", state, b) || r.FormValue("closeafter") == "state" {
				return nil
			}
		}
		select {
		case <-changed:
		case <-tick.C:
			// The password may be gone by now.
			name, password, _ := r.BasicAuth()
			if _, err := s.h.Store.Login(s.ctx, name, password); errors.Is(err, store.ErrLogin) {
				return nil
			}
			if ping == 0 && !send(": still here\n\n") || ping != 0 && !send("event: ping\ndata: {\"interval\":%d}\n\n", ping) {
				return nil
			}
		case <-r.Context().Done():
			return nil
		case <-s.h.Stop:
			return nil
		}
	}
}
