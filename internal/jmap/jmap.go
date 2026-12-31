// Package jmap serves JMAP (RFC 8620, 8621), over the same store as IMAP and the
// web interface.
//
// Every id is a letter and a number of the store. A message is in exactly one
// mailbox, which JMAP allows a server to demand, and which the session says.
package jmap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/infoma-tech/holub/internal/metrics"
	"github.com/infoma-tech/holub/internal/smtp"
	"github.com/infoma-tech/holub/internal/store"
)

const (
	core       = "urn:ietf:params:jmap:core"
	mailURN    = "urn:ietf:params:jmap:mail"
	submission = "urn:ietf:params:jmap:submission"

	maxUpload  = 50 << 20
	maxRequest = 10 << 20
	maxCalls   = 32
	maxObjects = 500
)

type Handler struct {
	Store      *store.Store
	Log        *slog.Logger
	Submission *smtp.Submission
	Stop       <-chan struct{} // ends the event streams
	Metrics    *metrics.Metrics
}

// Register adds the pages. All need an app password, as for mail programs.
func (h *Handler) Register(mux *http.ServeMux) {
	user := func(pattern string, serve func(*session, http.ResponseWriter, *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { h.withUser(w, r, serve) })
	}
	user("GET /.well-known/jmap", (*session).describe)
	user("POST /jmap/api", (*session).api)
	user("GET /jmap/events", (*session).events)
	user("POST /jmap/upload/{account}", (*session).upload)
	user("GET /jmap/download/{account}/{blob}/{name}", (*session).download)
}

// session is one request of a user.
type session struct {
	h       *Handler
	ctx     context.Context // outlives the connection: what was asked for is done
	user    store.User
	account *store.Account
	created map[string]string // ids of what this request created
}

func (h *Handler) withUser(w http.ResponseWriter, r *http.Request, serve func(*session, http.ResponseWriter, *http.Request) error) {
	ctx := context.WithoutCancel(r.Context())
	name, password, _ := r.BasicAuth()
	id, err := h.Store.Login(ctx, name, password)
	if errors.Is(err, store.ErrLogin) {
		if name != "" { // clients first ask without a password
			h.Metrics.Login("jmap", false)
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="Holub", charset="UTF-8"`)
		problem(w, http.StatusUnauthorized, "about:blank", "Log in with your address and an app password")
		return
	}
	s := &session{h: h, ctx: ctx, created: map[string]string{}}
	if err == nil {
		s.user, err = h.Store.User(ctx, id)
	}
	if err == nil {
		var release func()
		if s.account, release, err = h.Store.Account(ctx, id); err == nil {
			defer release()
			err = serve(s, w, r)
		}
	}
	var tooLarge *http.MaxBytesError
	switch {
	case err == nil:
	case errors.As(err, &tooLarge):
		problem(w, http.StatusRequestEntityTooLarge, "urn:ietf:params:jmap:error:limit", "Too large")
	case store.IsGone(err):
		problem(w, http.StatusNotFound, "about:blank", "Not found")
	default:
		h.Log.Error("jmap request", "path", r.URL.Path, "err", err)
		problem(w, http.StatusInternalServerError, "about:blank", "Something went wrong")
	}
}

// problem answers with an error for the whole request (RFC 7807).
func problem(w http.ResponseWriter, status int, kind, detail string) {
	p := map[string]any{"type": kind, "status": status, "detail": detail}
	if strings.HasSuffix(kind, ":limit") {
		p["limit"] = "maxSizeRequest"
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}

func reply(w http.ResponseWriter, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
	return nil
}

func (s *session) accountID() string { return id('a', s.user.ID) }

// describe is the session object, where a client starts.
func (s *session) describe(w http.ResponseWriter, r *http.Request) error {
	return reply(w, s.object(r))
}

func (s *session) object(r *http.Request) map[string]any {
	// An ingress provides TLS, so only a test on one's own machine is without.
	base := "https://" + r.Host
	name := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		name = h
	}
	if ip := net.ParseIP(name); r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" && (name == "localhost" || ip != nil && ip.IsLoopback()) {
		base = "http://" + r.Host
	}
	object := map[string]any{
		"capabilities": map[string]any{
			core: map[string]any{
				"maxSizeUpload": maxUpload, "maxConcurrentUpload": 4, "maxSizeRequest": maxRequest, "maxConcurrentRequests": 8,
				"maxCallsInRequest": maxCalls, "maxObjectsInGet": maxObjects, "maxObjectsInSet": maxObjects, "collationAlgorithms": []string{},
			},
			mailURN: struct{}{}, submission: struct{}{},
		},
		"accounts": map[string]any{s.accountID(): map[string]any{
			"name": s.user.Address, "isPersonal": true, "isReadOnly": false,
			"accountCapabilities": map[string]any{
				core: struct{}{},
				mailURN: map[string]any{
					"maxMailboxesPerEmail": 1, "maxMailboxDepth": nil, "maxSizeMailboxName": 200, "maxSizeAttachmentsPerEmail": maxUpload,
					"emailQuerySortOptions": sortOptions, "mayCreateTopLevelMailbox": true,
				},
				submission: map[string]any{"maxDelayedSend": 0, "submissionExtensions": struct{}{}},
			},
		}},
		"primaryAccounts": map[string]string{core: s.accountID(), mailURN: s.accountID(), submission: s.accountID()},
		"username":        s.user.Address,
		"apiUrl":          base + "/jmap/api",
		"downloadUrl":     base + "/jmap/download/{accountId}/{blobId}/{name}?type={type}",
		"uploadUrl":       base + "/jmap/upload/{accountId}",
		"eventSourceUrl":  base + "/jmap/events?types={types}&closeafter={closeafter}&ping={ping}",
	}
	object["state"] = hash(object)
	return object
}

// hash makes a state for what has no counter.
func hash(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

/* ── Ids ── */

func id(kind byte, n int64) string { return string(kind) + strconv.FormatInt(n, 10) }

// number returns the number in an id, or 0 if it is not an id of this kind.
func number(kind byte, s string) int64 {
	if len(s) < 2 || s[0] != kind || s[1] < '1' || s[1] > '9' {
		return 0
	}
	n, err := strconv.ParseInt(s[1:], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// known replaces "#name", which stands for something this request created.
func (s *session) known(ref string) string {
	if name, ok := strings.CutPrefix(ref, "#"); ok {
		return s.created[name]
	}
	return ref
}

/* ── Method calls ── */

// failure is an error that the client is told of, for a method or for one of
// the objects in a /set.
type failure struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Properties  []string `json:"properties,omitempty"`
	Recipients  []string `json:"invalidRecipients,omitempty"`
}

func (f *failure) Error() string { return f.Type + ": " + f.Description }

func fail(kind, format string, args ...any) *failure {
	return &failure{Type: kind, Description: fmt.Sprintf(format, args...)}
}

func invalid(property, format string, args ...any) *failure {
	f := fail("invalidProperties", format, args...)
	f.Properties = []string{property}
	return f
}

// call is a method call or a response: a name, arguments and the client's id.
type call struct {
	name string
	args json.RawMessage
	id   string
}

func (c *call) UnmarshalJSON(b []byte) error {
	var parts []json.RawMessage
	if err := json.Unmarshal(b, &parts); err != nil {
		return err
	}
	if len(parts) != 3 {
		return errors.New("a method call has three parts")
	}
	if err := json.Unmarshal(parts[0], &c.name); err != nil {
		return err
	}
	c.args = parts[1]
	return json.Unmarshal(parts[2], &c.id)
}

func (c call) MarshalJSON() ([]byte, error) { return json.Marshal([]any{c.name, c.args, c.id}) }

type method struct {
	capability string
	run        func(s *session, args json.RawMessage) (any, error)
}

// typed makes a method of a function that takes its arguments as a struct.
func typed[T any](capability string, run func(*session, T) (any, error)) method {
	return method{capability, func(s *session, raw json.RawMessage) (any, error) {
		var args struct {
			AccountID *string `json:"accountId"`
		}
		var rest T
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, fail("invalidArguments", "%v", err)
		}
		if capability != core {
			if args.AccountID == nil {
				return nil, fail("invalidArguments", "accountId is missing")
			} else if *args.AccountID != s.accountID() {
				return nil, fail("accountNotFound", "")
			}
		}
		if err := strict(raw, &rest); err != nil {
			return nil, fail("invalidArguments", "%v", err)
		}
		return run(s, rest)
	}}
}

// strict refuses fields that do not exist.
func strict(raw json.RawMessage, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

var methods map[string]method

func init() { // not in the declaration, because EmailSubmission/set calls Email/set
	methods = map[string]method{
		"Core/echo":               {core, func(_ *session, args json.RawMessage) (any, error) { return args, nil }},
		"Mailbox/get":             typed(mailURN, (*session).mailboxGet),
		"Mailbox/changes":         typed(mailURN, (*session).mailboxChanges),
		"Mailbox/query":           typed(mailURN, (*session).mailboxQuery),
		"Mailbox/queryChanges":    typed(mailURN, (*session).queryChanges),
		"Mailbox/set":             typed(mailURN, (*session).mailboxSet),
		"Thread/get":              typed(mailURN, (*session).threadGet),
		"Thread/changes":          typed(mailURN, (*session).threadChanges),
		"Email/get":               typed(mailURN, (*session).emailGet),
		"Email/changes":           typed(mailURN, (*session).emailChanges),
		"Email/query":             typed(mailURN, (*session).emailQuery),
		"Email/queryChanges":      typed(mailURN, (*session).queryChanges),
		"Email/set":               typed(mailURN, (*session).emailSet),
		"Email/import":            typed(mailURN, (*session).emailImport),
		"Identity/get":            typed(submission, (*session).identityGet),
		"Identity/changes":        typed(submission, (*session).identityChanges),
		"Identity/set":            typed(submission, (*session).identitySet),
		"SearchSnippet/get":       typed(mailURN, (*session).snippetGet),
		"EmailSubmission/get":     typed(submission, (*session).submissionGet),
		"EmailSubmission/changes": typed(submission, (*session).submissionChanges),
		"EmailSubmission/query":   typed(submission, (*session).submissionQuery),
		"EmailSubmission/set":     typed(submission, (*session).submissionSet),
	}
}

func (s *session) api(w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequest))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return err
		}
		return nil // the client is gone
	}
	if !json.Valid(body) {
		problem(w, http.StatusBadRequest, "urn:ietf:params:jmap:error:notJSON", "The request is not JSON")
		return nil
	}
	var request struct {
		Using       []string          `json:"using"`
		MethodCalls []call            `json:"methodCalls"`
		CreatedIDs  map[string]string `json:"createdIds"`
	}
	if err := json.Unmarshal(body, &request); err != nil || request.Using == nil || request.MethodCalls == nil {
		problem(w, http.StatusBadRequest, "urn:ietf:params:jmap:error:notRequest", "The request needs using and methodCalls")
		return nil
	}
	for _, c := range request.Using {
		if c != core && c != mailURN && c != submission {
			problem(w, http.StatusBadRequest, "urn:ietf:params:jmap:error:unknownCapability", c)
			return nil
		}
	}
	if len(request.MethodCalls) > maxCalls {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusBadRequest)
		return json.NewEncoder(w).Encode(map[string]any{"type": "urn:ietf:params:jmap:error:limit", "status": 400, "limit": "maxCallsInRequest"})
	}
	for k, v := range request.CreatedIDs {
		s.created[k] = v
	}
	responses := []call{}
	for _, c := range request.MethodCalls {
		responses = append(responses, s.run(c, request.Using, responses)...)
	}
	out := map[string]any{"methodResponses": responses, "sessionState": s.object(r)["state"]}
	if request.CreatedIDs != nil {
		out["createdIds"] = s.created
	}
	return reply(w, out)
}

// more is a result that comes with the response of another method.
type more struct {
	result any
	name   string
	next   any
}

func (s *session) run(c call, using []string, before []call) []call {
	answer := func(name string, v any) call {
		b, err := json.Marshal(v)
		if err != nil {
			s.h.Log.Error("jmap response", "method", c.name, "err", err)
			name, b = "error", json.RawMessage(`{"type":"serverFail"}`)
		}
		return call{name, b, c.id}
	}
	m, ok := methods[c.name]
	if !ok || !slices.Contains(using, m.capability) {
		return []call{answer("error", fail("unknownMethod", ""))}
	}
	args, err := resolve(c.args, before)
	var result any
	if err == nil {
		result, err = m.run(s, args)
	}
	if f, ok := errors.AsType[*failure](err); ok {
		return []call{answer("error", f)}
	} else if err != nil {
		s.h.Log.Error("jmap method", "method", c.name, "err", err)
		return []call{answer("error", fail("serverFail", ""))}
	}
	if r, ok := result.(more); ok {
		return []call{answer(c.name, r.result), answer(r.name, r.next)}
	}
	return []call{answer(c.name, result)}
}

// resolve fills in arguments that point to the result of an earlier call, such
// as {"#ids": {"resultOf": "0", "name": "Email/query", "path": "/ids"}}.
func resolve(raw json.RawMessage, before []call) (json.RawMessage, error) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil || args == nil {
		return nil, fail("invalidArguments", "the arguments are not an object")
	}
	changed := false
	for key, value := range args {
		name, ok := strings.CutPrefix(key, "#")
		if !ok {
			continue
		}
		var ref struct{ ResultOf, Name, Path string }
		if _, twice := args[name]; twice {
			return nil, fail("invalidArguments", "%s is given twice", name)
		}
		if err := json.Unmarshal(value, &ref); err != nil {
			return nil, fail("invalidResultReference", "%v", err)
		}
		i := slices.IndexFunc(before, func(c call) bool { return c.id == ref.ResultOf })
		if i < 0 || before[i].name != ref.Name {
			return nil, fail("invalidResultReference", "no result %q of %s", ref.ResultOf, ref.Name)
		}
		d := json.NewDecoder(bytes.NewReader(before[i].args))
		d.UseNumber()
		var result any
		if err := d.Decode(&result); err != nil {
			return nil, err
		}
		found, ok := point(result, strings.Split(ref.Path, "/")[1:])
		if !ok || !strings.HasPrefix(ref.Path, "/") {
			return nil, fail("invalidResultReference", "nothing at %q", ref.Path)
		}
		b, err := json.Marshal(found)
		if err != nil {
			return nil, err
		}
		delete(args, key)
		args[name] = b
		changed = true
	}
	if !changed {
		return raw, nil
	}
	return json.Marshal(args)
}

// point follows a JSON pointer, in which * stands for every item of a list.
func point(v any, path []string) (any, bool) {
	if len(path) == 0 {
		return v, true
	}
	key := strings.NewReplacer("~1", "/", "~0", "~").Replace(path[0])
	switch v := v.(type) {
	case map[string]any:
		child, ok := v[key]
		if !ok {
			return nil, false
		}
		return point(child, path[1:])
	case []any:
		if key != "*" {
			i, err := strconv.Atoi(key)
			if err != nil || i < 0 || i >= len(v) {
				return nil, false
			}
			return point(v[i], path[1:])
		}
		all := []any{}
		for _, item := range v {
			found, ok := point(item, path[1:])
			if !ok {
				return nil, false
			}
			if list, ok := found.([]any); ok {
				all = append(all, list...)
			} else {
				all = append(all, found)
			}
		}
		return all, true
	}
	return nil, false
}

/* ── What /get, /changes and /set have in common ── */

type getArgs struct {
	AccountID  string   `json:"accountId"`
	IDs        []string `json:"ids"` // null: all
	Properties []string `json:"properties"`
}

func (s *session) got(state string, list []map[string]any, missing []string) any {
	if list == nil {
		list = []map[string]any{}
	}
	if missing == nil {
		missing = []string{}
	}
	return map[string]any{"accountId": s.accountID(), "state": state, "list": list, "notFound": missing}
}

// choose keeps the properties that were asked for.
func choose(object map[string]any, properties []string) (map[string]any, error) {
	if properties == nil {
		return object, nil
	}
	out := map[string]any{"id": object["id"]}
	for _, p := range properties {
		v, ok := object[p]
		if !ok {
			return nil, fail("invalidArguments", "there is no property %q", p)
		}
		out[p] = v
	}
	return out, nil
}

type changesArgs struct {
	AccountID  string `json:"accountId"`
	SinceState string `json:"sinceState"`
	MaxChanges *int   `json:"maxChanges"`
}

type changes struct {
	AccountID      string   `json:"accountId"`
	OldState       string   `json:"oldState"`
	NewState       string   `json:"newState"`
	HasMoreChanges bool     `json:"hasMoreChanges"`
	Created        []string `json:"created"`
	Updated        []string `json:"updated"`
	Destroyed      []string `json:"destroyed"`
}

func (s *session) state() (string, error) {
	n, err := s.account.State(s.ctx)
	return strconv.FormatInt(n, 10), err
}

// changed goes through the change log. The function names the object that an
// entry is about, or "", and tells whether it was created there and whether it
// exists now.
func (s *session) changed(args changesArgs, object func(store.LogEntry) (name string, created, exists bool, err error)) (changes, error) {
	out := changes{AccountID: s.accountID(), OldState: args.SinceState, NewState: args.SinceState, Created: []string{}, Updated: []string{}, Destroyed: []string{}}
	most := maxObjects
	if args.MaxChanges != nil {
		if most = min(most, *args.MaxChanges); most <= 0 {
			return out, fail("invalidArguments", "maxChanges must be above 0")
		}
	}
	since, err := strconv.ParseInt(args.SinceState, 10, 64)
	if err != nil {
		return out, fail("cannotCalculateChanges", "")
	}
	now, err := s.account.State(s.ctx)
	if err != nil {
		return out, err
	} else if since > now || since < 0 {
		return out, fail("cannotCalculateChanges", "")
	}
	log, err := s.account.Log(s.ctx, since)
	if err != nil {
		return out, err
	}
	type seen struct{ created, exists bool }
	objects := map[string]*seen{}
	var order []string
	for _, e := range log {
		name, created, exists, err := object(e)
		if err != nil {
			return out, err
		}
		if name != "" && objects[name] == nil {
			if len(order) == most {
				out.HasMoreChanges = true
				break
			}
			objects[name] = &seen{}
			order = append(order, name)
		}
		if name != "" {
			o := objects[name]
			o.created, o.exists = o.created || created, exists
		}
		out.NewState = strconv.FormatInt(e.State, 10)
	}
	for _, name := range order {
		switch o := objects[name]; {
		case o.created && o.exists:
			out.Created = append(out.Created, name)
		case o.exists:
			out.Updated = append(out.Updated, name)
		case !o.created:
			out.Destroyed = append(out.Destroyed, name)
		}
	}
	return out, nil
}

// queryChanges sends the client back to /query, which is fast enough.
func (s *session) queryChanges(json.RawMessage) (any, error) {
	return nil, fail("cannotCalculateChanges", "")
}

type setArgs struct {
	AccountID string                                `json:"accountId"`
	IfInState *string                               `json:"ifInState"`
	Create    map[string]json.RawMessage            `json:"create"`
	Update    map[string]map[string]json.RawMessage `json:"update"`
	Destroy   []string                              `json:"destroy"`
}

type setResult struct {
	AccountID    string              `json:"accountId"`
	OldState     string              `json:"oldState"`
	NewState     string              `json:"newState"`
	Created      map[string]any      `json:"created"`
	Updated      map[string]any      `json:"updated"`
	Destroyed    []string            `json:"destroyed"`
	NotCreated   map[string]*failure `json:"notCreated"`
	NotUpdated   map[string]*failure `json:"notUpdated"`
	NotDestroyed map[string]*failure `json:"notDestroyed"`
}

// setter does the work of a /set, one object at a time.
type setter struct {
	create  func(json.RawMessage) (map[string]any, error)
	update  func(id string, patch map[string]json.RawMessage) error
	destroy func(id string) error
}

func (s *session) set(args setArgs, state func() (string, error), do setter) (*setResult, error) {
	if len(args.Create)+len(args.Update)+len(args.Destroy) > maxObjects {
		return nil, fail("requestTooLarge", "at most %d objects", maxObjects)
	}
	out := &setResult{AccountID: s.accountID(), Created: map[string]any{}, Updated: map[string]any{}, Destroyed: []string{},
		NotCreated: map[string]*failure{}, NotUpdated: map[string]*failure{}, NotDestroyed: map[string]*failure{}}
	var err error
	if out.OldState, err = state(); err != nil {
		return nil, err
	}
	if args.IfInState != nil && *args.IfInState != out.OldState {
		return nil, fail("stateMismatch", "")
	}
	// The one object fails, not the others.
	explain := func(err error) *failure {
		f, ok := errors.AsType[*failure](err)
		switch {
		case ok:
			return f
		case store.IsGone(err), errors.Is(err, store.ErrNoMailbox):
			return fail("notFound", "")
		}
		s.h.Log.Error("jmap set", "err", err)
		return fail("serverFail", "")
	}
	for _, name := range s.creationOrder(args.Create) {
		object, err := do.create(args.Create[name])
		if err != nil {
			out.NotCreated[name] = explain(err)
			continue
		}
		out.Created[name] = object
		s.created[name], _ = object["id"].(string)
	}
	for ref, patch := range args.Update {
		if err := do.update(s.known(ref), patch); err != nil {
			out.NotUpdated[ref] = explain(err)
		} else {
			out.Updated[s.known(ref)] = nil
		}
	}
	for _, ref := range args.Destroy {
		if err := do.destroy(s.known(ref)); err != nil {
			out.NotDestroyed[ref] = explain(err)
		} else {
			out.Destroyed = append(out.Destroyed, s.known(ref))
		}
	}
	out.NewState, err = state()
	return out, err
}

// creationOrder puts objects behind those they refer to, such as a mailbox
// behind its parent.
func (s *session) creationOrder(create map[string]json.RawMessage) []string {
	var order []string
	done := map[string]bool{}
	var visit func(string)
	visit = func(name string) {
		if done[name] {
			return
		}
		done[name] = true
		var fields map[string]any
		_ = json.Unmarshal(create[name], &fields)
		if parent, ok := fields["parentId"].(string); ok {
			if other, ok := strings.CutPrefix(parent, "#"); ok && create[other] != nil {
				visit(other)
			}
		}
		order = append(order, name)
	}
	names := make([]string, 0, len(create))
	for name := range create {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		visit(name)
	}
	return order
}

/* ── Files ── */

func (s *session) upload(w http.ResponseWriter, r *http.Request) error {
	if r.PathValue("account") != s.accountID() {
		problem(w, http.StatusNotFound, "about:blank", "No such account")
		return nil
	}
	name, size, err := s.account.SaveUpload(http.MaxBytesReader(w, r.Body, maxUpload))
	if errors.Is(err, store.ErrUploads) {
		problem(w, http.StatusInsufficientStorage, "about:blank", "Too many files that no message uses. They are deleted after a day.")
		return nil
	} else if err != nil {
		return err
	}
	kind := r.Header.Get("Content-Type")
	if kind == "" {
		kind = "application/octet-stream"
	}
	b, err := json.Marshal(map[string]any{"accountId": s.accountID(), "blobId": "U" + name, "type": kind, "size": size})
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(b)
	return nil
}

func (s *session) download(w http.ResponseWriter, r *http.Request) error {
	if r.PathValue("account") != s.accountID() {
		problem(w, http.StatusNotFound, "about:blank", "No such account")
		return nil
	}
	return s.openBlob(r.PathValue("blob"), func(content io.Reader) error {
		kind := r.FormValue("type")
		if kind == "" || strings.ContainsAny(kind, "\r\n") {
			kind = "application/octet-stream"
		}
		w.Header().Set("Content-Type", kind)
		// The type is up to the client, so a browser must never show the file here.
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+strings.ReplaceAll(url.QueryEscape(r.PathValue("name")), "+", "%20"))
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
		w.Header().Set("Cache-Control", "private, immutable, max-age=31536000")
		_, _ = io.Copy(w, content)
		return nil
	})
}

// openBlob opens a raw message (G and its hash), a part of one (P, the hash and
// the part) or an upload (U and its name).
func (s *session) openBlob(blob string, use func(io.Reader) error) error {
	if name, ok := strings.CutPrefix(blob, "U"); ok {
		f, err := s.account.OpenUpload(name)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		return use(f)
	}
	kind, rest := "", ""
	if blob != "" {
		kind, rest = blob[:1], blob[1:]
	}
	name, partID, _ := strings.Cut(rest, "-")
	if b, err := hex.DecodeString(name); err != nil || len(b) != sha256.Size || strings.ToLower(name) != name {
		return errNoBlob
	}
	f, err := s.account.OpenBlob(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	switch {
	case kind == "G" && partID == "":
		return use(f)
	case kind == "P" && partID != "":
		return openPart(f, partID, use)
	}
	return errNoBlob
}
