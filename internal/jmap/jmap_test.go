package jmap

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/infoma-tech/holub/internal/smtp"
	"github.com/infoma-tech/holub/internal/store"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type object = map[string]any

type fixture struct {
	*testing.T
	url, password string
	account       *store.Account
	store         *store.Store
}

func setup(t *testing.T) fixture {
	t.Helper()
	ctx := t.Context()
	st, err := store.Open(ctx, t.TempDir())
	must(t, err)
	t.Cleanup(func() { must(t, st.Close()) })
	must(t, st.AddDomain(ctx, "example.org"))
	must(t, st.AddAccount(ctx, "ann@example.org"))
	must(t, st.AddAccount(ctx, "ben@example.org"))
	must(t, st.AddAlias(ctx, "sales@example.org", "ann@example.org"))
	password, err := st.AddPassword(ctx, "ann@example.org", "test")
	must(t, err)
	account, release, err := st.Account(ctx, 1)
	must(t, err)
	t.Cleanup(release)

	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	stop := make(chan struct{})
	mux := http.NewServeMux()
	(&Handler{Store: st, Log: log, Stop: stop,
		Submission: &smtp.Submission{Hostname: "mx.example.org", Store: st, Log: log, TempDir: t.TempDir(), Queued: func(int64) {}}}).Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(stop) })
	return fixture{t, server.URL, password, account, st}
}

func (f fixture) request(method, path string, body io.Reader) *http.Response {
	f.Helper()
	r, err := http.NewRequestWithContext(f.Context(), method, f.url+path, body)
	must(f.T, err)
	r.SetBasicAuth("ann@example.org", f.password)
	res, err := http.DefaultClient.Do(r)
	must(f.T, err)
	f.Cleanup(func() { _ = res.Body.Close() })
	return res
}

func (f fixture) read(res *http.Response) string {
	f.Helper()
	b, err := io.ReadAll(res.Body)
	must(f.T, err)
	return string(b)
}

type answer struct {
	name string
	args object
}

// calls sends pairs of a method and its arguments as JSON, in which ACC is the
// account.
func (f fixture) calls(pairs ...string) []answer {
	f.Helper()
	var list []string
	for i := 0; i < len(pairs); i += 2 {
		args := strings.Replace(pairs[i+1], "{", `{"accountId":"a1",`, 1)
		list = append(list, fmt.Sprintf(`[%q,%s,"%d"]`, pairs[i], strings.Replace(args, ",}", "}", 1), i/2))
	}
	res := f.request("POST", "/jmap/api", strings.NewReader(`{"using":["`+core+`","`+mailURN+`","`+submission+`"],"methodCalls":[`+strings.Join(list, ",")+`]}`))
	text := f.read(res)
	var out struct{ MethodResponses [][]json.RawMessage }
	if err := json.Unmarshal([]byte(text), &out); err != nil || res.StatusCode != http.StatusOK {
		f.Fatalf("%s: %s", res.Status, text)
	}
	var answers []answer
	for _, r := range out.MethodResponses {
		var a answer
		must(f.T, json.Unmarshal(r[0], &a.name))
		must(f.T, json.Unmarshal(r[1], &a.args))
		answers = append(answers, a)
	}
	return answers
}

// call is for a single method that has to work.
func (f fixture) call(method, args string) object {
	f.Helper()
	a := f.calls(method, args)[0]
	if a.name != method {
		f.Fatalf("%s %s: %v", method, args, a.args)
	}
	return a.args
}

// at follows a path such as "list/0/id".
func at(v any, path string) any {
	found, _ := point(v, strings.Split(path, "/"))
	return found
}

func (f fixture) equal(what string, got, want any) {
	f.Helper()
	b, err := json.Marshal(want)
	must(f.T, err)
	var normal any
	must(f.T, json.Unmarshal(b, &normal))
	if !reflect.DeepEqual(got, normal) {
		f.Errorf("%s: got %v, want %v", what, got, normal)
	}
}

// box returns the id of a mailbox by its role.
func (f fixture) box(role store.Role) string {
	f.Helper()
	list, err := f.account.Mailboxes(f.Context())
	must(f.T, err)
	return id('b', list[slices.IndexFunc(list, func(m store.Mailbox) bool { return m.Role == role })].ID)
}

func (f fixture) deliver(raw string) {
	f.Helper()
	must(f.T, f.account.Deliver(f.Context(), store.Inbox, strings.NewReader(strings.ReplaceAll(raw, "\n", "\r\n")), time.Now()))
}

func (f fixture) state() string { return f.call("Mailbox/get", `{"ids":[]}`)["state"].(string) }

func TestSessionAndErrors(t *testing.T) {
	f := setup(t)
	var session object
	must(t, json.NewDecoder(f.request("GET", "/.well-known/jmap", nil).Body).Decode(&session))
	f.equal("api", session["apiUrl"], f.url+"/jmap/api")
	f.equal("account", at(session, "accounts/a1/name"), "ann@example.org")

	bad := f
	bad.password = "wrong"
	if res := bad.request("GET", "/.well-known/jmap", nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong password: %s", res.Status)
	}
	for body, want := range map[string]string{
		`{`:                                "notJSON",
		`{"using":[]}`:                     "notRequest",
		`{"using":[],"methodCalls":[[]]}`:  "notRequest",
		`{"using":["x"],"methodCalls":[]}`: "unknownCapability",
		`{"using":[],"methodCalls":[` + strings.Repeat(`["a",{},"0"],`, 40) + `["a",{},"0"]]}`: "limit",
	} {
		res := f.request("POST", "/jmap/api", strings.NewReader(body))
		if text := f.read(res); res.StatusCode != http.StatusBadRequest || !strings.Contains(text, want) {
			t.Errorf("%.40s: %s %s", body, res.Status, text)
		}
	}
	for _, tt := range [][3]string{
		{"Nothing/get", `{}`, "unknownMethod"},
		{"Email/get", `{"accountId":"a2","ids":[]}`, "accountNotFound"},
		{"Email/get", `{"ids":[],"nonsense":1}`, "invalidArguments"},
		{"Email/get", `{"#ids":{"resultOf":"9","name":"Email/query","path":"/ids"}}`, "invalidResultReference"},
		{"Email/set", `{"ifInState":"77"}`, "stateMismatch"},
		{"Email/changes", `{"sinceState":"9999"}`, "cannotCalculateChanges"},
		{"Email/query", `{"filter":{"bcc":"x"}}`, "unsupportedFilter"},
		{"Email/query", `{"sort":[{"property":"x"}]}`, "unsupportedSort"},
		{"Email/query", `{"anchor":"m9"}`, "anchorNotFound"},
	} {
		if a := f.calls(tt[0], tt[1])[0]; a.name != "error" || a.args["type"] != tt[2] {
			t.Errorf("%s %s: %v, want %s", tt[0], tt[1], a, tt[2])
		}
	}
	f.equal("echo", at(f.call("Core/echo", `{"x":[1]}`), "x"), []int{1})
}

func TestMailboxes(t *testing.T) {
	f := setup(t)
	before := f.state()
	made := f.call("Mailbox/set", `{"create":{"a":{"name":"Bills","parentId":"#z","isSubscribed":true},"z":{"name":"Work","parentId":null},"r":{"name":"X","role":"archive"},"s":{"name":"a/b"}}}`)
	work, bills := at(made, "created/z/id").(string), at(made, "created/a/id").(string)
	f.equal("a role", at(made, "notCreated/r/type"), "invalidProperties")
	f.equal("a slash", at(made, "notCreated/s/type"), "invalidProperties")
	got := f.call("Mailbox/get", `{"ids":["`+bills+`"],"properties":["name","parentId","isSubscribed"]}`)
	f.equal("child", at(got, "list/0"), object{"id": bills, "name": "Bills", "parentId": work, "isSubscribed": true})

	f.deliver("Subject: one\n\nx")
	inbox := f.box(store.Inbox)
	f.equal("inbox", at(f.call("Mailbox/get", `{"ids":["`+inbox+`"],"properties":["name","role","totalEmails","unreadEmails","unreadThreads"]}`), "list/0"),
		object{"id": inbox, "name": "Inbox", "role": "inbox", "totalEmails": 1, "unreadEmails": 1, "unreadThreads": 1})
	f.equal("by role", f.call("Mailbox/query", `{"filter":{"role":"inbox"}}`)["ids"], []string{inbox})
	f.equal("by parent", f.call("Mailbox/query", `{"filter":{"parentId":"`+work+`"}}`)["ids"], []string{bills})
	if first := at(f.call("Mailbox/query", `{"sort":[{"property":"sortOrder"},{"property":"name"}]}`), "ids/0"); first != inbox {
		t.Errorf("first is %v", first)
	}

	changed := f.call("Mailbox/changes", `{"sinceState":"`+before+`"}`)
	f.equal("created", changed["created"], []string{work, bills})
	f.call("Mailbox/set", `{"update":{"`+bills+`":{"parentId":null,"name":"Paid"}}}`)
	if _, err := f.account.Mailbox(t.Context(), "Paid"); err != nil {
		t.Errorf("rename: %v", err)
	}
	gone := f.call("Mailbox/set", `{"destroy":["`+work+`","`+inbox+`"]}`)
	f.equal("destroyed", gone["destroyed"], []string{work})
	f.equal("inbox stays", at(gone, "notDestroyed/"+inbox+"/type"), "mailboxHasEmail")
	state := f.state()
	f.deliver("Subject: two\n\nx")
	f.equal("only counts", f.call("Mailbox/changes", `{"sinceState":"`+state+`"}`)["updatedProperties"], []string{"totalEmails", "unreadEmails", "totalThreads", "unreadThreads"})
}

const mixed = `From: =?utf-8?q?=D0=9E=D0=BB=D1=8F?= <olya@example.net>
To: ann@example.org, "B, C" <bc@example.org>
Subject: =?utf-8?b?0J/RgNC40LLRltGC?=
Message-ID: <1@example.net>
Date: Mon, 28 Dec 2026 23:30:00 -0500
List-Post: <mailto:list@example.net>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary=a

--a
Content-Type: multipart/alternative; boundary=b

--b
Content-Type: text/plain; charset=windows-1251
Content-Transfer-Encoding: quoted-printable

=CF=F0=E8=E2=B3=F2
--b
Content-Type: text/html; charset=utf-8

<p>hello</p>
--b--
--a
Content-Type: application/pdf; name=bill.pdf
Content-Disposition: attachment; filename=bill.pdf
Content-Transfer-Encoding: base64

JVBERg==
--a--
`

func TestReadEmail(t *testing.T) {
	f := setup(t)
	f.deliver(mixed)
	a := f.calls("Email/query", `{"filter":{"text":"привіт"},"calculateTotal":true}`,
		"Email/get", `{"#ids":{"resultOf":"0","name":"Email/query","path":"/ids"},"fetchAllBodyValues":true}`,
		"Thread/get", `{"#ids":{"resultOf":"1","name":"Email/get","path":"/list/*/threadId"}}`)
	f.equal("total", a[0].args["total"], 1)
	m := at(a[1].args, "list/0")
	for path, want := range map[string]any{
		"from": []object{{"name": "Оля", "email": "olya@example.net"}}, "to/1/name": "B, C", "subject": "Привіт",
		"messageId": []string{"1@example.net"}, "sentAt": "2026-12-28T23:30:00-05:00", "cc": nil, "hasAttachment": true,
		"textBody/0/partId": "1.1", "htmlBody/0/partId": "1.2", "attachments/0/name": "bill.pdf", "attachments/0/size": 4,
		"keywords": object{}, "mailboxIds": object{f.box(store.Inbox): true},
	} {
		f.equal(path, at(m, path), want)
	}
	f.equal("text", at(m, "bodyValues").(object)["1.1"].(object)["value"], "Привіт")
	f.equal("thread", at(a[2].args, "list/0/emailIds"), []any{at(m, "id")})

	res := f.request("GET", "/jmap/download/a1/"+at(m, "attachments/0/blobId").(string)+"/my%20bill.pdf?type=text/html", nil)
	if text := f.read(res); text != "%PDF" || !strings.Contains(res.Header.Get("Content-Disposition"), "attachment; filename*=UTF-8''my%20bill.pdf") {
		t.Errorf("download: %q %v", text, res.Header)
	}
	if raw := f.read(f.request("GET", "/jmap/download/a1/"+at(m, "blobId").(string)+"/x", nil)); !strings.HasPrefix(raw, "From: =?utf-8?q") {
		t.Errorf("raw message: %.60q", raw)
	}
	for _, bad := range []string{"a1/G..%2F..%2Fmail.db", "a1/Ux%2F..", "a2/" + at(m, "blobId").(string), "a1/G" + strings.Repeat("0", 64), "a1/" + strings.Replace(at(m, "blobId").(string), "G", "P", 1) + "-9"} {
		if res := f.request("GET", "/jmap/download/"+bad+"/x", nil); res.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %s", bad, res.Status)
		}
	}

	special := at(f.call("Email/get", `{"ids":["m1"],"properties":["header:List-Post:asURLs","header:To","header:X:all","bodyStructure"],"bodyProperties":["type","partId"]}`), "list/0")
	f.equal("urls", at(special, "header:List-Post:asURLs"), []string{"mailto:list@example.net"})
	f.equal("raw header", at(special, "header:To"), ` ann@example.org, "B, C" <bc@example.org>`)
	f.equal("no header", at(special, "header:X:all"), []string{})
	f.equal("structure", at(special, "bodyStructure/subParts/0/subParts/1"), object{"type": "text/html", "partId": "1.2"})
	cut := f.call("Email/get", `{"ids":["m1"],"properties":["bodyValues"],"fetchTextBodyValues":true,"maxBodyValueBytes":5}`)
	f.equal("cut", at(cut, "list/0/bodyValues").(object)["1.1"], object{"value": "Пр", "isTruncated": true, "isEncodingProblem": false})
}

func TestQuery(t *testing.T) {
	f := setup(t)
	f.deliver("From: bob@x.example\nMessage-ID: <1@x>\nSubject: apple pie\n\nsweet")
	f.deliver("From: carl@x.example\nMessage-ID: <2@x>\nReferences: <1@x>\nSubject: Re: apple pie\n\n" + strings.Repeat("long ", 500))
	f.deliver("From: bob@x.example\nMessage-ID: <3@x>\nSubject: zebra\n\nnothing")
	f.call("Email/set", `{"update":{"m1":{"keywords/$seen":true},"m2":{"keywords":{"$flagged":true}}}}`)
	for query, want := range map[string][]string{
		`{}`:                       {"m3", "m2", "m1"},
		`{"collapseThreads":true}`: {"m3", "m2"},
		`{"position":1,"limit":1}`: {"m2"},
		`{"position":-1}`:          {"m1"},
		`{"anchor":"m2","anchorOffset":-1,"limit":2}`:                                                                       {"m3", "m2"},
		`{"sort":[{"property":"receivedAt"},{"property":"size"}]}`:                                                          nil,
		`{"sort":[{"property":"subject"}]}`:                                                                                 {"m1", "m2", "m3"},
		`{"sort":[{"property":"hasKeyword","keyword":"$flagged","isAscending":false},{"property":"subject"}]}`:              {"m2", "m1", "m3"},
		`{"filter":{"from":"bob"}}`:                                                                                         {"m3", "m1"},
		`{"filter":{"from":"bob","subject":"app"}}`:                                                                         {"m1"},
		`{"filter":{"text":"\"pie apple\""}}`:                                                                               {},
		`{"filter":{"text":"!!"}}`:                                                                                          {},
		`{"filter":{"hasKeyword":"$seen"}}`:                                                                                 {"m1"},
		`{"filter":{"notKeyword":"$seen"}}`:                                                                                 {"m3", "m2"},
		`{"filter":{"someInThreadHaveKeyword":"$seen"}}`:                                                                    {"m2", "m1"},
		`{"filter":{"allInThreadHaveKeyword":"$seen"}}`:                                                                     {},
		`{"filter":{"noneInThreadHaveKeyword":"$flagged"}}`:                                                                 {"m3"},
		`{"filter":{"minSize":1000}}`:                                                                                       {"m2"},
		`{"filter":{"maxSize":1000}}`:                                                                                       {"m3", "m1"},
		`{"filter":{"before":"2020-01-01T00:00:00Z"}}`:                                                                      {},
		`{"filter":{"after":"2020-01-01T00:00:00Z","hasAttachment":false}}`:                                                 {"m3", "m2", "m1"},
		`{"filter":{"inMailbox":"` + f.box(store.Trash) + `"}}`:                                                             {},
		`{"filter":{"inMailboxOtherThan":["` + f.box(store.Inbox) + `"]}}`:                                                  {},
		`{"filter":{"operator":"OR","conditions":[{"subject":"zebra"},{"hasKeyword":"$seen"}]}}`:                            {"m3", "m1"},
		`{"filter":{"operator":"NOT","conditions":[{"subject":"zebra"},{"hasKeyword":"$seen"}]}}`:                           {"m2"},
		`{"filter":{"operator":"AND","conditions":[{"from":"bob"},{"operator":"NOT","conditions":[{"subject":"zebra"}]}]}}`: {"m1"},
	} {
		if got := f.call("Email/query", query)["ids"]; want != nil {
			f.equal(query, got, want)
		}
	}
}

func TestChanges(t *testing.T) {
	f := setup(t)
	f.deliver("Message-ID: <1@x>\nSubject: a\n\nx")
	f.deliver("Message-ID: <2@x>\nSubject: b\n\nx")
	start := f.state()
	f.deliver("Message-ID: <3@x>\nReferences: <1@x>\nSubject: Re: a\n\nx")
	f.deliver("Message-ID: <4@x>\nSubject: c\n\nx")
	f.deliver("Message-ID: <5@x>\nSubject: short life\n\nx")
	f.call("Email/set", `{"update":{"m1":{"keywords/$seen":true},"m4":{"mailboxIds":{"`+f.box(store.Archive)+`":true}}},"destroy":["m2","m5"]}`)
	want := func(method, args string, created, updated, destroyed []string) object {
		t.Helper()
		c := f.call(method, args)
		f.equal(method+" created", c["created"], created)
		f.equal(method+" updated", c["updated"], updated)
		f.equal(method+" destroyed", c["destroyed"], destroyed)
		return c
	}
	want("Email/changes", `{"sinceState":"`+start+`"}`, []string{"m3", "m4"}, []string{"m1"}, []string{"m2"})
	want("Thread/changes", `{"sinceState":"`+start+`"}`, []string{"t4"}, []string{"t1"}, []string{"t2"})
	want("Email/changes", `{"sinceState":"`+f.state()+`"}`, []string{}, []string{}, []string{})

	// Small steps lead to the same end.
	seen := map[string]bool{}
	for state, more := start, true; more; {
		c := f.call("Email/changes", `{"sinceState":"`+state+`","maxChanges":1}`)
		for _, kind := range []string{"created", "updated"} {
			for _, id := range c[kind].([]any) {
				seen[id.(string)] = true
			}
		}
		for _, id := range c["destroyed"].([]any) {
			delete(seen, id.(string))
		}
		more = c["hasMoreChanges"].(bool)
		if more && c["newState"] == state {
			t.Fatal("no progress")
		}
		state = c["newState"].(string)
	}
	f.equal("in steps", any(object{"m1": seen["m1"], "m2": seen["m2"], "m3": seen["m3"], "m4": seen["m4"], "m5": seen["m5"]}), object{"m1": true, "m2": false, "m3": true, "m4": true, "m5": false})
}

func TestWriteEmail(t *testing.T) {
	f := setup(t)
	res := f.request("POST", "/jmap/upload/a1", bytes.NewReader([]byte{0, 1, 2, 255}))
	var upload struct{ BlobID string }
	must(t, json.Unmarshal([]byte(f.read(res)), &upload))
	if res.StatusCode != http.StatusCreated {
		t.Fatal(res.Status)
	}
	drafts := f.box(store.Drafts)
	made := f.call("Email/set", `{"create":{"d":{"mailboxIds":{"`+drafts+`":true},"keywords":{"$draft":true,"$seen":true},
		"from":[{"name":"Анна","email":"ann@example.org"}],"to":[{"name":null,"email":"ben@example.org"}],"subject":"Рахунок",
		"header:X-Tag:asText":"тег","inReplyTo":["1@x"],
		"textBody":[{"partId":"t","type":"text/plain"}],"htmlBody":[{"partId":"h","type":"text/html"}],
		"attachments":[{"blobId":"`+upload.BlobID+`","type":"application/octet-stream","name":"дані.bin"}],
		"bodyValues":{"t":{"value":"десять\nевро"},"h":{"value":"<p>десять</p>"}}}}}`)
	email, _ := at(made, "created/d/id").(string)
	if email == "" {
		t.Fatal(made)
	}
	m := at(f.call("Email/get", `{"ids":["`+email+`"],"properties":["from","subject","inReplyTo","messageId","keywords","textBody","htmlBody","attachments","bodyValues","header:X-Tag:asText"],"fetchAllBodyValues":true}`), "list/0")
	for path, want := range map[string]any{
		"from/0/name": "Анна", "subject": "Рахунок", "inReplyTo": []string{"1@x"}, "header:X-Tag:asText": "тег", "keywords": object{"$draft": true, "$seen": true},
		"attachments/0/name": "дані.bin", "attachments/0/size": 4, "htmlBody/0/type": "text/html",
	} {
		f.equal(path, at(m, path), want)
	}
	f.equal("text", at(m, "bodyValues").(object)[at(m, "textBody/0/partId").(string)].(object)["value"], "десять\nевро\n")
	if at(m, "messageId/0") == nil {
		t.Error("no Message-ID")
	}
	if b := f.read(f.request("GET", "/jmap/download/a1/"+at(m, "attachments/0/blobId").(string)+"/x", nil)); b != "\x00\x01\x02\xff" {
		t.Errorf("attachment: %q", b)
	}

	for name, tt := range map[string][2]string{
		"no mailbox":    {`{}`, "invalidProperties"},
		"two mailboxes": {`{"mailboxIds":{"b1":true,"b2":true}}`, "tooManyMailboxes"},
		"lost mailbox":  {`{"mailboxIds":{"b99":true}}`, "invalidProperties"},
		"lost blob":     {`{"mailboxIds":{"b1":true},"attachments":[{"blobId":"Gx","type":"a/b"}]}`, "blobNotFound"},
		"line break":    {`{"mailboxIds":{"b1":true},"header:X-A":"a\r\nBcc: x@y"}`, "invalidProperties"},
		"bad address":   {`{"mailboxIds":{"b1":true},"to":[{"email":"a@b\r\nX: y"}]}`, "invalidProperties"},
		"bad type":      {`{"mailboxIds":{"b1":true},"textBody":[{"partId":"x"}]}`, "invalidProperties"},
		"unknown":       {`{"mailboxIds":{"b1":true},"nonsense":1}`, "invalidProperties"},
	} {
		if got := at(f.call("Email/set", `{"create":{"x":`+tt[0]+`}}`), "notCreated/x/type"); got != tt[1] {
			t.Errorf("%s: %v, want %s", name, got, tt[1])
		}
	}
	for patch, want := range map[string]string{
		`{"subject":"x"}`: "invalidProperties", `{"mailboxIds":{}}`: "invalidProperties", `{"keywords/a b":true}`: "invalidProperties", `{"keywords":{},"keywords/$seen":true}`: "invalidPatch",
	} {
		if got := at(f.call("Email/set", `{"update":{"`+email+`":`+patch+`}}`), "notUpdated/"+email+"/type"); got != want {
			t.Errorf("%s: %v, want %s", patch, got, want)
		}
	}
	f.equal("lost email", at(f.call("Email/set", `{"update":{"m99":{"keywords/$seen":true}}}`), "notUpdated/m99/type"), "notFound")
}

func TestImportAndSubmit(t *testing.T) {
	f := setup(t)
	raw := "From: sales@example.org\r\nTo: ben@example.org\r\nBcc: ann@example.org\r\nMessage-ID: <s@example.org>\r\nSubject: hi\r\n\r\nhello\r\n"
	var upload struct{ BlobID string }
	must(t, json.Unmarshal([]byte(f.read(f.request("POST", "/jmap/upload/a1", strings.NewReader(raw)))), &upload))
	drafts, sent := f.box(store.Drafts), f.box(store.Sent)
	got := f.call("Email/import", `{"emails":{"e":{"blobId":"`+upload.BlobID+`","mailboxIds":{"`+drafts+`":true},"keywords":{"$draft":true},"receivedAt":"2020-01-02T03:04:05Z"}}}`)
	email, _ := at(got, "created/e/id").(string)
	if email == "" {
		t.Fatal(got)
	}
	f.equal("date", at(f.call("Email/get", `{"ids":["`+email+`"],"properties":["receivedAt"]}`), "list/0/receivedAt"), "2020-01-02T03:04:05Z")

	identities := f.call("Identity/get", `{"ids":null}`)
	var identity string
	for _, i := range identities["list"].([]any) {
		if at(i, "email") == "sales@example.org" {
			identity = at(i, "id").(string)
		}
	}
	send := func(rest string) answer {
		return f.calls("EmailSubmission/set", `{"create":{"s":{"identityId":"`+identity+`","emailId":"`+email+`"`+rest+`}}}`)[0]
	}
	f.equal("bad recipient", at(send(`,"envelope":{"mailFrom":{"email":"sales@example.org"},"rcptTo":[{"email":"nobody@example.org"}]}`).args, "notCreated/s/invalidRecipients"), []string{"nobody@example.org"})
	f.equal("bad sender", at(send(`,"envelope":{"mailFrom":{"email":"ben@example.org"},"rcptTo":[{"email":"ben@example.org"}]}`).args, "notCreated/s/type"), "forbiddenMailFrom")
	f.equal("nobody", at(send(`,"envelope":{"mailFrom":{"email":"sales@example.org"},"rcptTo":[]}`).args, "notCreated/s/type"), "noRecipients")

	a := f.calls("EmailSubmission/set", `{"create":{"s":{"identityId":"`+identity+`","emailId":"`+email+`"}},
		"onSuccessUpdateEmail":{"#s":{"mailboxIds":{"`+sent+`":true},"keywords/$draft":null}}}`)
	if len(a) != 2 || a[1].name != "Email/set" || at(a[0].args, "created/s/undoStatus") != "final" {
		t.Fatal(a)
	}
	f.equal("moved", at(f.call("Email/get", `{"ids":["`+email+`"],"properties":["mailboxIds","keywords"]}`), "list/0"),
		object{"id": email, "mailboxIds": object{sent: true}, "keywords": object{}})
	queued, err := f.account.Outgoing(t.Context())
	must(t, err)
	if len(queued) != 2 {
		t.Errorf("queued: %+v", queued)
	}
	if list, err := f.account.Messages(t.Context(), store.Sent); err != nil || len(list) != 1 {
		t.Errorf("%d in Sent, %v", len(list), err)
	}
}

func TestEvents(t *testing.T) {
	f := setup(t)
	res := f.request("GET", "/jmap/events?types=Email&closeafter=state&ping=0", nil)
	lines := bufio.NewScanner(res.Body)
	lines.Scan() // it listens
	f.deliver("Subject: x\n\nx")
	var all string
	for lines.Scan() {
		all += lines.Text() + "\n"
	}
	if want := `data: {"@type":"StateChange","changed":{"a1":{"Email":"` + f.state() + `"}}}`; !strings.Contains(all, want) {
		t.Errorf("got %q, want %q", all, want)
	}
}
