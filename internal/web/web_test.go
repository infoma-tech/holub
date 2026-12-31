package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/infoma-tech/holub/internal/config"
	"github.com/infoma-tech/holub/internal/discovery"
	"github.com/infoma-tech/holub/internal/journal"
	"github.com/infoma-tech/holub/internal/message"
	"github.com/infoma-tech/holub/internal/metrics"
	"github.com/infoma-tech/holub/internal/monitor"
	"github.com/infoma-tech/holub/internal/outbound"
	"github.com/infoma-tech/holub/internal/smtp"
	"github.com/infoma-tech/holub/internal/store"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	*testing.T
	url    string
	store  *store.Store
	client *http.Client
}

// noDNS knows no names.
type noDNS struct{}

func (noDNS) none() error { return &net.DNSError{Err: "no such host", IsNotFound: true} }

func (d noDNS) LookupTXT(context.Context, string) ([]string, error)        { return nil, d.none() }
func (d noDNS) LookupMX(context.Context, string) ([]*net.MX, error)        { return nil, d.none() }
func (d noDNS) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) { return nil, d.none() }
func (d noDNS) LookupAddr(context.Context, string) ([]string, error)       { return nil, d.none() }

// setup runs a server with the accounts ann (an admin, alias sales) and ben, and
// logs ann in.
func setup(t *testing.T) fixture {
	t.Helper()
	ctx, temp := t.Context(), t.TempDir()
	st, err := store.Open(ctx, temp)
	must(t, err)
	t.Cleanup(func() { must(t, st.Close()) })
	must(t, st.AddDomain(ctx, "example.org"))
	must(t, st.AddAccount(ctx, "ann@example.org"))
	must(t, st.AddAccount(ctx, "ben@example.org"))
	must(t, st.AddAlias(ctx, "sales@example.org", "ann@example.org"))
	must(t, st.SetAdmin(ctx, "ann@example.org", true))

	recent := journal.New()
	log := slog.New(recent.Handler(slog.NewTextHandler(t.Output(), nil)))
	c := config.Config{Hostname: "mx.example.org", DataDir: temp, PublicIPs: []netip.Addr{netip.MustParseAddr("192.0.2.1")}}
	counts := metrics.New()
	watch := &monitor.Monitor{Config: c, Store: st, Log: log, Metrics: counts, Resolver: noDNS{}, Queue: outbound.NewQueue(st, log, nil)}
	h := &Handler{Config: c, Store: st, Log: log, Journal: recent, Metrics: counts, Monitor: watch,
		Submission: &smtp.Submission{Hostname: "mx.example.org", Store: st, Log: log, TempDir: t.TempDir(), Queued: func(int64) {}}}
	server := httptest.NewUnstartedServer(nil)
	server.Config = h.Server()
	server.StartTLS() // the cookies need it
	t.Cleanup(server.Close)
	f := fixture{T: t, url: server.URL, store: st}
	f.client = f.login("ann@example.org")
	return f
}

func (f fixture) login(address string) *http.Client {
	f.Helper()
	password, err := f.store.ResetWebPassword(f.Context(), address)
	must(f.T, err)
	client := f.anonymous()
	r, err := client.PostForm(f.url+"/login", url.Values{"address": {address}, "password": {password}})
	must(f.T, err)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK || !strings.HasPrefix(r.Request.URL.Path, "/mail/") {
		f.Fatalf("login of %s: %s at %s", address, r.Status, r.Request.URL)
	}
	return client
}

func (f fixture) anonymous() *http.Client {
	jar, err := cookiejar.New(nil)
	must(f.T, err)
	client := &http.Client{Jar: jar, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	f.Cleanup(client.CloseIdleConnections)
	return client
}

func (f fixture) get(path string) (*http.Response, string) {
	f.Helper()
	return f.answer(f.client.Get(f.url + path))
}

func (f fixture) post(path string, form url.Values) (*http.Response, string) {
	f.Helper()
	return f.answer(f.client.PostForm(f.url+path, form))
}

func (f fixture) answer(r *http.Response, err error) (*http.Response, string) {
	f.Helper()
	must(f.T, err)
	defer func() { _ = r.Body.Close() }()
	b, err := io.ReadAll(r.Body)
	must(f.T, err)
	return r, string(b)
}

// account opens an account until the end of the test.
func (f fixture) account(address string) *store.Account {
	f.Helper()
	id, err := f.store.Lookup(f.Context(), address)
	must(f.T, err)
	a, release, err := f.store.Account(f.Context(), id)
	must(f.T, err)
	f.Cleanup(release)
	return a
}

func (f fixture) deliver(lines ...string) store.Message {
	f.Helper()
	a := f.account("ann@example.org")
	must(f.T, a.Deliver(f.Context(), store.Inbox, strings.NewReader(strings.Join(lines, "\r\n")), time.Now()))
	list := f.messages("ann@example.org", store.Inbox)
	return slices.MaxFunc(list, func(a, b store.Message) int { return int(a.ID - b.ID) })
}

func (f fixture) messages(address string, role store.Role) []store.Message {
	f.Helper()
	list, err := f.account(address).Messages(f.Context(), role)
	must(f.T, err)
	return list
}

func num(id int64) string { return strconv.FormatInt(id, 10) }

func contains(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("no %q in the page", w)
		}
	}
}

func TestAccess(t *testing.T) {
	f := setup(t)
	nobody := f.anonymous()
	nobody.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for _, path := range []string{"/", "/mail/1", "/events", "/message/1/body", "/message/1/source", "/compose", "/settings", "/admin", "/admin/queue"} {
		r, _ := f.answer(nobody.Get(f.url + path))
		if r.StatusCode != http.StatusSeeOther || r.Header.Get("Location") != "/login" {
			t.Errorf("%s without a login: %s", path, r.Status)
		}
	}
	request, err := http.NewRequest("GET", f.url+"/mail/1", nil)
	must(t, err)
	request.Header.Set("Datastar-Request", "true")
	if r, _ := f.answer(nobody.Do(request)); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("open page without a login: %s", r.Status)
	}

	_, page := f.get("/compose?to=ben%40example.org&datastar=%7B%7D")
	contains(t, page, `data-page-url="/compose?to=ben%40example.org"`)
	_, page = f.get("/compose?datastar=%7B%7D")
	contains(t, page, `data-page-url="/compose"`)

	if r, _ := f.get("/admin"); r.StatusCode != http.StatusOK {
		t.Errorf("admin: %s", r.Status)
	}
	ben := f
	ben.client = f.login("ben@example.org")
	for _, path := range []string{"/admin", "/admin/domains", "/admin/monitoring", "/admin/queue"} {
		if r, _ := ben.get(path); r.StatusCode != http.StatusNotFound {
			t.Errorf("%s for a user: %s", path, r.Status)
		}
	}
	if r, _ := ben.post("/admin/accounts", url.Values{"address": {"x@example.org"}}); r.StatusCode != http.StatusNotFound {
		t.Errorf("new account by a user: %s", r.Status)
	}
	// Ids of messages are only valid in one's own account.
	m := f.deliver("From: a@b.example", "Subject: secret", "", "x")
	if r, _ := ben.get("/message/" + num(m.ID) + "/source"); r.StatusCode != http.StatusNotFound {
		t.Errorf("message of another account: %s", r.Status)
	}

	f.post("/logout", nil)
	if r, _ := f.get("/settings"); r.Request.URL.Path != "/login" {
		t.Error("still logged in after the logout")
	}
}

func TestCrossOriginPost(t *testing.T) {
	f := setup(t)
	r, err := http.NewRequest("POST", f.url+"/settings/profile", strings.NewReader("name=Evil"))
	must(t, err)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if r, _ := f.answer(f.client.Do(r)); r.StatusCode != http.StatusForbidden {
		t.Errorf("status %s", r.Status)
	}
}

func TestLoginTries(t *testing.T) {
	f := setup(t)
	client, last := f.anonymous(), 0
	for range freeTries + 1 {
		r, _ := f.answer(client.PostForm(f.url+"/login", url.Values{"address": {"Ben@example.org"}, "password": {"wrong"}}))
		last = r.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("status %d after %d tries", last, freeTries+1)
	}
	var limit tries
	now := time.Now()
	for range freeTries {
		if !limit.allow("a", now) {
			t.Fatal("refused too early")
		}
	}
	if limit.allow("a", now) || !limit.allow("b", now) || !limit.allow("a", now.Add(tryEvery+time.Second)) {
		t.Error("the limit does not go by address and time")
	}
}

func TestReader(t *testing.T) {
	f := setup(t)
	const subject = `$_x @get('/evil') <script>alert(1)</script> "`
	m := f.deliver("From: Bob <bob@b.example>", "To: ann@example.org", "Subject: "+subject, "Message-ID: <1@b>", "",
		"See https://b.example/a?b=1&c=2. <img src=x>", "", "On Monday Ann wrote:", "> old")
	r, page := f.get("/mail/1/" + num(m.Thread))
	if r.StatusCode != http.StatusOK || !strings.Contains(r.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("%s, %v", r.Status, r.Header)
	}
	contains(t, page, `<a href="https://b.example/a?b=1&amp;c=2" target="_blank" rel="noopener noreferrer">`, "&lt;img src=x&gt;", "&lt;script&gt;alert(1)", "bob@b.example")
	if strings.Contains(page, "<script>alert(1)") {
		t.Error("the subject is not escaped")
	}
	for _, code := range regexp.MustCompile(` data-(?:on|init|text|show|bind|signals|attr|class|effect)[^=\s]*="([^"]*)"`).FindAllStringSubmatch(page, -1) {
		if strings.Contains(code[1], "evil") {
			t.Errorf("text of the message in an expression: %s", code[1])
		}
	}

	// An open page gets only the application.
	request, err := http.NewRequest("GET", f.url+"/mail/1", nil)
	must(t, err)
	request.Header.Set("Datastar-Request", "true")
	if _, part := f.answer(f.client.Do(request)); !strings.HasPrefix(part, `<div class="r-shell`) || strings.Contains(part, "ruta-toasts") {
		t.Errorf("unexpected part: %.100s", part)
	}
}

func TestHTMLMessage(t *testing.T) {
	f := setup(t)
	m := f.deliver("From: bob@b.example", "Subject: x", "MIME-Version: 1.0", "Content-Type: multipart/mixed; boundary=b", "",
		"--b", "Content-Type: text/html", "", `<script>x()</script><a href="javascript:x()" onclick="x()">a</a><img src="https://b.example/i.gif">`,
		"--b", "Content-Type: text/html; name=evil.html", "Content-Disposition: attachment; filename=evil.html", "", "<script>x()</script>", "--b--")
	path := "/message/" + num(m.ID)
	r, body := f.get(path + "/body")
	for _, bad := range []string{"<script", "javascript:", "onclick", "https://b.example"} {
		if strings.Contains(body, bad) {
			t.Errorf("%q is still there: %s", bad, body)
		}
	}
	policy := r.Header.Get("Content-Security-Policy")
	contains(t, policy, "default-src 'none'", "sandbox")
	if strings.Contains(policy, "script-src") || strings.Contains(policy, "https:") {
		t.Errorf("policy %q", policy)
	}
	if _, body := f.get(path + "/body?pictures=1"); !strings.Contains(body, "https://b.example/i.gif") {
		t.Error("the pictures are not shown")
	}
	index := 0
	for index < 5 {
		r, _ = f.get(path + "/part/" + strconv.Itoa(index))
		if r.StatusCode == http.StatusOK && strings.Contains(r.Header.Get("Content-Disposition"), "evil.html") {
			break
		}
		index++
	}
	if !strings.HasPrefix(r.Header.Get("Content-Disposition"), "attachment") || strings.Contains(r.Header.Get("Content-Type"), "html") {
		t.Errorf("attachment: %v", r.Header)
	}
}

func TestMessageWithoutSender(t *testing.T) {
	f := setup(t)
	f.deliver("Subject: nobody wrote this", "", "x")
	r, page := f.get("/mail/1")
	if r.StatusCode != http.StatusOK {
		t.Errorf("the mailbox: %s", r.Status)
	}
	contains(t, page, "(no sender)", "nobody wrote this")
}

func TestActions(t *testing.T) {
	f := setup(t)
	m := f.deliver("From: bob@b.example", "Subject: x", "", "x")
	thread := num(m.Thread)
	f.post("/mail/1/"+thread+"/seen", nil)
	if !f.messages("ann@example.org", store.Inbox)[0].Seen() {
		t.Error("not marked as read")
	}
	f.post("/mail/1", url.Values{"thread": {thread}, "do": {"star"}})
	if !f.messages("ann@example.org", store.Inbox)[0].Has(`\Flagged`) {
		t.Error("no star")
	}
	_, page := f.post("/mail/1", url.Values{"thread": {thread}, "do": {"archive"}})
	contains(t, page, `data-flash="Archived"`)
	if len(f.messages("ann@example.org", store.Archive)) != 1 || len(f.messages("ann@example.org", store.Inbox)) != 0 {
		t.Error("not archived")
	}
}

var keyField = regexp.MustCompile(`name="key" value="([^"]+)"`)

// submit sends the form of the composer, with a file.
func (f fixture) submit(path string, form url.Values, file string) (*http.Response, string) {
	f.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for name, values := range form {
		for _, v := range values {
			must(f.T, w.WriteField(name, v))
		}
	}
	if file != "" {
		part, err := w.CreateFormFile("file", "note.txt")
		must(f.T, err)
		_, err = io.WriteString(part, file)
		must(f.T, err)
	}
	must(f.T, w.Close())
	return f.answer(f.client.Post(f.url+path, w.FormDataContentType(), &b))
}

func TestComposeAndSend(t *testing.T) {
	f := setup(t)
	original := f.deliver("From: Ben <ben@example.org>", "To: sales@example.org", "Subject: Offer", "Message-ID: <offer@example.org>", "", "How much?")
	id := num(original.ID)
	_, page := f.get("/compose?reply=" + id)
	contains(t, page, `value="Re: Offer"`, "&gt; How much?", `value="offer@example.org"`, `<option value="sales@example.org" selected`)
	form := url.Values{"key": {keyField.FindStringSubmatch(page)[1]}, "answers": {id}, "references": {"offer@example.org"}, "from": {"sales@example.org"},
		"to": {"Ben <ben@example.org>", "unfinished"}, "subject": {"Re: Offer"}, "text": {"Ten"}, "back": {"/mail/1"}}

	// The draft is saved twice. The second time its file comes from the first.
	_, files := f.submit("/draft", form, "content of the note")
	keep := regexp.MustCompile(`name="keep" value="([^"]+)"`).FindStringSubmatch(files)
	if keep == nil {
		t.Fatalf("no file in %s", files)
	}
	form["keep"] = keep[1:]
	form["text"] = []string{"Ten euros"}
	f.submit("/draft", form, "") // the page misses the answer to this one
	f.submit("/draft", form, "")
	drafts := f.messages("ann@example.org", store.Drafts)
	if len(drafts) != 1 || !drafts[0].Attachments || drafts[0].Preview != "Ten euros" {
		t.Fatalf("drafts: %+v", drafts)
	}
	_, page = f.get(draftLink(drafts[0]))
	contains(t, page, "Ten euros", "note.txt", form.Get("key"))

	_, page = f.submit("/send", form, "")
	contains(t, page, "Not an address: unfinished")
	form["to"] = []string{"Ben <ben@example.org>", "nobody@example.org"}
	_, page = f.submit("/send", form, "")
	contains(t, page, "No such address: nobody@example.org")
	form["to"] = form["to"][:1]
	form["bcc"] = []string{"hidden@elsewhere.example"}
	if r, page := f.submit("/send", form, ""); r.Request.URL.Path != "/mail/1" || !strings.Contains(page, `data-flash="Sent"`) {
		t.Fatalf("sent: %s at %s", r.Status, r.Request.URL)
	}
	// Once more, as after a double click: nothing goes out a second time, and a
	// late save does not bring the draft back.
	form.Del("keep")
	f.submit("/send", form, "")
	f.submit("/draft", form, "")
	if n := len(f.messages("ann@example.org", store.Drafts)); n != 0 {
		t.Errorf("%d drafts are left", n)
	}
	sent := f.messages("ann@example.org", store.Sent)
	if len(sent) != 1 || sent[0].Thread != original.Thread {
		t.Fatalf("sent: %+v", sent)
	}
	out, err := f.account("ann@example.org").Outgoing(t.Context())
	must(t, err)
	if len(out) != 2 || out[0].Sender != "sales@example.org" {
		t.Errorf("queue: %+v", out)
	}
	_, page = f.get("/admin/queue")
	contains(t, page, "hidden@elsewhere.example", "message submitted", "from=sales@example.org", "data-log=")
	change := func(do string, o store.Outgoing) string {
		_, page := f.post("/admin/queue", url.Values{"do": {do}, "account": {"1"}, "id": {strconv.FormatInt(o.ID, 10)}})
		return page
	}
	contains(t, change("retry", out[0]), "Trying again")
	contains(t, change("cancel", out[0]), "Taken out of the queue")
	contains(t, change("cancel", out[0]), "has left the queue")
	if r, _ := f.post("/admin/queue", url.Values{"do": {"cancel"}, "account": {"99"}, "id": {"1"}}); r.StatusCode != http.StatusNotFound {
		t.Errorf("queue of an unknown account: %s", r.Status)
	}
	if out, err = f.account("ann@example.org").Outgoing(t.Context()); err != nil || len(out) != 1 {
		t.Errorf("queue: %+v, %v", out, err)
	}
	blob, err := f.account("ann@example.org").OpenBlob(sent[0].Blob)
	must(t, err)
	defer func() { _ = blob.Close() }()
	if m := message.Read(blob); len(m.Parts) != 1 || m.Parts[0].Name != "note.txt" || strings.TrimSpace(m.Text) != "Ten euros" {
		t.Errorf("message: %+v", m)
	}
	if !f.messages("ann@example.org", store.Inbox)[0].Has(`\Answered`) {
		t.Error("the original is not marked as answered")
	}
}

func TestSettings(t *testing.T) {
	f := setup(t)
	_, page := f.post("/settings/profile", url.Values{"name": {"Ann  Lee"}, "language": {"uk"}})
	contains(t, page, `lang="uk"`, `value="Ann Lee"`, "Збережено")

	_, page = f.post("/settings/devices", url.Values{"name": {"phone"}})
	found := regexp.MustCompile(`value="([a-z0-9-]{20,})"`).FindStringSubmatch(page)
	if found == nil {
		t.Fatal("no app password in the page")
	}
	if _, err := f.store.Login(t.Context(), "ann@example.org", found[1]); err != nil {
		t.Errorf("app password: %v", err)
	}
	contains(t, page, `aria-label="QR-код: iPhone, iPad"`, `aria-label="QR-код: Android"`)
	f.post("/settings/devices/remove", url.Values{"name": {"phone"}})
	if _, err := f.store.Login(t.Context(), "ann@example.org", found[1]); err == nil {
		t.Error("the app password still works")
	}

	password, err := f.store.ResetWebPassword(t.Context(), "ann@example.org")
	must(t, err)
	if r, _ := f.get("/settings"); r.Request.URL.Path != "/login" {
		t.Error("a new password does not end the sessions")
	}
	f.post("/login", url.Values{"address": {"ann@example.org"}, "password": {password}})
	_, page = f.post("/settings/password", url.Values{"current": {"wrong"}, "new": {"long enough 1"}})
	contains(t, page, `data-tone="danger"`)
	r, page := f.post("/settings/password", url.Values{"current": {password}, "new": {"long enough 1"}})
	if r.Request.URL.Path != "/settings" || !strings.Contains(page, `data-tone="success"`) {
		t.Error("the session is lost after a change of the password")
	}
	if _, err := f.store.WebLogin(t.Context(), "ann@example.org", "long enough 1"); err != nil {
		t.Error(err)
	}
}

func TestAdmin(t *testing.T) {
	f := setup(t)
	_, page := f.post("/admin/domains", url.Values{"domain": {"Example.COM"}})
	contains(t, page, "v=DMARC1", "_domainkey.example.com")
	_, page = f.post("/admin/accounts", url.Values{"address": {"new@example.com"}})
	contains(t, page, "new@example.com", `id="web-password"`)
	_, page = f.post("/admin/accounts", url.Values{"address": {"new@example.com"}})
	contains(t, page, `data-tone="danger"`)
	_, page = f.post("/admin/accounts", url.Values{"address": {"x@unknown.example"}})
	contains(t, page, "Add the domain first.")
	f.post("/admin/aliases", url.Values{"alias": {"info@example.com"}, "address": {"new@example.com"}})
	if _, err := f.store.Lookup(t.Context(), "info@example.com"); err != nil {
		t.Error(err)
	}

	// The dialogs send the domain in a field of its own.
	_, page = f.post("/admin/accounts", url.Values{"address": {"carl"}, "domain": {"example.com"}, "name": {"Carl  C"}})
	contains(t, page, `value="carl@example.com"`, "Carl C")
	f.post("/admin/aliases", url.Values{"alias": {"help"}, "domain": {"example.org"}, "address": {"carl@example.com"}})
	if _, err := f.store.Lookup(t.Context(), "help@example.org"); err != nil {
		t.Error(err)
	}
}

func TestFolders(t *testing.T) {
	f := setup(t)
	r, _ := f.post("/folders", url.Values{"name": {"Work"}})
	if !strings.HasPrefix(r.Request.URL.Path, "/mail/") {
		t.Errorf("a new folder leads to %s", r.Request.URL)
	}
	_, page := f.post("/folders", url.Values{"name": {"Bills"}, "in": {"Work"}})
	contains(t, page, `<span class="r-tree-label">Work</span>`, `<span class="r-tree-label">Bills</span>`, `data-in="Work/Bills"`)
	if _, err := f.account("ann@example.org").Mailbox(t.Context(), "Work/Bills"); err != nil {
		t.Error(err)
	}
	_, page = f.post("/folders", url.Values{"name": {"Bills"}, "in": {"Work"}})
	contains(t, page, `data-tone="danger"`)
	_, page = f.post("/folders", url.Values{"name": {"News"}, "in": {"INBOX"}})
	contains(t, page, `<span class="r-tree-label">News</span>`, `data-in="INBOX/News"`, `href="/mail/1"`)

	account := f.account("ann@example.org")
	f.post("/folders/move", url.Values{"path": {"Work"}, "in": {"INBOX/News"}, "back": {"/mail/1"}})
	if _, err := account.Mailbox(t.Context(), "INBOX/News/Work/Bills"); err != nil {
		t.Error(err)
	}
	f.post("/folders/move", url.Values{"path": {"INBOX/News/Work"}, "name": {"Job"}, "in": {""}})
	if _, err := account.Mailbox(t.Context(), "Job/Bills"); err != nil {
		t.Error(err)
	}
	_, page = f.post("/folders/move", url.Values{"path": {"Job"}, "in": {"Job/Bills"}})
	contains(t, page, `data-tone="danger"`)
	for _, form := range []url.Values{{"path": {"INBOX"}, "in": {"Job"}}, {"path": {"Job"}, "in": {"Trash"}}, {"path": {"None"}}} {
		if r, _ := f.post("/folders/move", form); r.StatusCode != http.StatusNotFound {
			t.Errorf("%v: %s", form, r.Status)
		}
	}
}

func TestWholeMailbox(t *testing.T) {
	f := setup(t)
	var last store.Message
	for i := range 3 {
		last = f.deliver("From: bob@b.example", fmt.Sprintf("Subject: s%d", i), "", "x")
	}
	_, page := f.get("/mail/1")
	contains(t, page, `name="all"`, `value="`+num(last.ID)+`"`)
	late := f.deliver("From: bob@b.example", "Subject: late", "", "x")
	if r, _ := f.post("/mail/1", url.Values{"do": {"trash"}, "all": {"x"}}); r.StatusCode != http.StatusNotFound {
		t.Errorf("a bad id: %s", r.Status)
	}
	f.post("/mail/1", url.Values{"do": {"trash"}, "all": {num(last.ID)}})
	if inbox := f.messages("ann@example.org", store.Inbox); len(inbox) != 1 || inbox[0].ID != late.ID {
		t.Errorf("inbox: %+v", inbox)
	}
	trash := f.messages("ann@example.org", store.Trash)
	if len(trash) != 3 {
		t.Fatalf("trash: %+v", trash)
	}
	f.post("/mail/"+num(trash[0].Mailbox)+"/empty", nil)
	if left := f.messages("ann@example.org", store.Trash); len(left) != 0 {
		t.Errorf("left in trash: %+v", left)
	}
}

func TestEvents(t *testing.T) {
	f := setup(t)
	r, err := f.client.Get(f.url + "/events")
	must(t, err)
	defer func() { _ = r.Body.Close() }()
	b := make([]byte, 100)
	read := func(r *http.Response) string {
		n, err := r.Body.Read(b)
		must(t, err)
		return string(b[:n])
	}
	before := read(r)
	f.deliver("From: bob@b.example", "Subject: x", "", "x")
	if after := read(r); after == before || !strings.HasPrefix(after, "data: ") {
		t.Errorf("%q after %q", after, before)
	}

	f.post("/login", url.Values{"address": {"ann@example.org"}, "password": {"wrong"}})
	contains(t, read(r), "event: log\ndata: 2\n")

	ben := f.login("ben@example.org")
	r2, err := ben.Get(f.url + "/events")
	must(t, err)
	defer func() { _ = r2.Body.Close() }()
	if text := read(r2); !strings.HasPrefix(text, "data: ") || strings.Contains(text, "log") {
		t.Errorf("a user gets %q", text)
	}
}

func TestSetupLink(t *testing.T) {
	h := &Handler{Config: config.Config{Hostname: "mx.example.org"}, Log: slog.New(slog.DiscardHandler)}
	account := discovery.Account{Address: "ann@example.org", Name: "Ann", Password: "app-password"}
	fetch := func(token string) (int, string) {
		r, w := httptest.NewRequest("GET", "/setup/"+token, nil), httptest.NewRecorder()
		r.SetPathValue("token", token)
		h.setup(w, r)
		return w.Code, w.Body.String()
	}
	fresh := h.setups.add(account, time.Now())
	for range 2 {
		if code, body := fetch(fresh); code != http.StatusOK || !strings.Contains(body, "<string>app-password</string>") {
			t.Errorf("fresh link: %d %s", code, body)
		}
	}
	old := h.setups.add(account, time.Now().Add(-setupTime))
	for _, token := range []string{old, "guess"} {
		if code, body := fetch(token); code != http.StatusNotFound || strings.Contains(body, "app-password") {
			t.Errorf("%s: %d %s", token, code, body)
		}
	}
}

func TestMonitoring(t *testing.T) {
	f := setup(t)
	now := time.Now()
	must(t, f.store.AddTraffic(t.Context(), []store.Traffic{
		{Hour: now.Truncate(time.Hour), Event: metrics.Received, Count: 41},
		{Hour: now.Truncate(time.Hour), Event: metrics.Junk, Count: 1},
		{Hour: now.Truncate(time.Hour).Add(-72 * time.Hour), Event: metrics.Received, Count: 100},
	}))
	must(t, f.store.AddBounce(t.Context(), store.Bounce{At: now, Sender: "ann@example.org", Recipient: "x@elsewhere.example", Reason: "no PTR record"}))
	_, page := f.get("/admin/monitoring")
	contains(t, page, "still running", ">42<", "x@elsewhere.example", "no PTR record")

	_, page = f.post("/admin/monitoring/check", nil)
	contains(t, page, "Reverse DNS of 192.0.2.1", "for the PTR record mx.example.org", "example.org: MX", "example.org: DKIM", "ed1, rsa1")
	_, page = f.get("/admin/monitoring?period=month")
	contains(t, page, ">142<")
}

func TestRemoveFolderInTree(t *testing.T) {
	f := setup(t)
	a := f.account("ann@example.org")
	for _, path := range []string{"Work", "Work/Bills", "Work/Bills/2026", "Other", "Third", "Fourth"} {
		must(t, a.CreateMailbox(t.Context(), path))
	}
	_, page := f.get("/mail/1")
	contains(t, page, "Delete the folder Work/Bills", "all mail in it: Work? The folders inside it go too: Bills, Bills/2026.")
	if strings.Contains(page, "Delete the folder Inbox") {
		t.Error("the inbox can be deleted")
	}
	for _, c := range []struct{ path, back, at, text string }{
		{"Fourth", "//elsewhere.example/", "/settings/folders", "Folder deleted"},
		{"Other", "https://elsewhere.example/", "/settings/folders", "Folder deleted"},
		{"Third", "/admin/monitoring?period=month", "/admin/monitoring", "Folder deleted"},
		{"Work/Bills/2026", "/mail/1?q=x", "/mail/1", "Folder deleted"},
	} {
		r, page := f.post("/settings/folders/remove", url.Values{"path": {c.path}, "back": {c.back}})
		if r.Request.URL.Path != c.at {
			t.Errorf("%s: at %s", c.path, r.Request.URL)
		}
		contains(t, page, c.text)
	}
	id := ""
	list, err := a.Mailboxes(t.Context())
	must(t, err)
	for _, m := range list {
		if m.Path == "Work/Bills" {
			id = strconv.FormatInt(m.ID, 10)
		}
	}
	r, _ := f.post("/settings/folders/remove", url.Values{"path": {"Work"}, "back": {"/mail/" + id}})
	if r.StatusCode != http.StatusOK || r.Request.URL.Path != "/mail/1" {
		t.Errorf("after deleting the folder around the open one: %s at %s", r.Status, r.Request.URL)
	}
	if list, err = a.Mailboxes(t.Context()); err != nil || slices.ContainsFunc(list, func(m store.Mailbox) bool { return m.Role == "" }) {
		t.Errorf("left: %v, %v", list, err)
	}
	must(t, a.CreateMailbox(t.Context(), "Safe"))
	must(t, a.RenameMailbox(t.Context(), "Archive", "Safe/Archive"))
	_, page = f.post("/settings/folders/remove", url.Values{"path": {"Safe"}, "back": {"/mail/1"}})
	contains(t, page, "Move that one out first")
}

func TestFilterPages(t *testing.T) {
	f := setup(t)
	a := f.account("ann@example.org")
	must(t, a.CreateMailbox(t.Context(), "Bills"))
	m, err := a.Mailbox(t.Context(), "Bills")
	must(t, err)
	folder := strconv.FormatInt(m.ID, 10)
	f.deliver("From: <bill@shop.example>", "To: ann@example.org", "Subject: Invoice", "", "x")

	_, page := f.get("/settings/filters/new?from=bill%40shop.example")
	contains(t, page, `value="bill@shop.example"`, ">Bills<")
	_, page = f.post("/settings/filters", url.Values{"id": {"0"}, "from": {"shop"}})
	contains(t, page, "at least one action", `value="shop"`)

	_, page = f.post("/settings/filters", url.Values{"id": {"0"}, "from": {"shop"}, "subject": {"invoice"}, "folder": {folder}, "seen": {"on"}, "existing": {"on"}})
	contains(t, page, "that matched: 1", "From: shop, subject: invoice", "To the folder Bills, mark as read")
	if n := len(f.messages("ann@example.org", store.Inbox)); n != 0 {
		t.Errorf("%d in the inbox", n)
	}

	_, page = f.get("/settings/filters/1")
	contains(t, page, "Change the filter", `value="invoice"`)
	_, page = f.post("/settings/filters", url.Values{"id": {"1"}, "to": {"sales"}, "star": {"on"}})
	contains(t, page, "Filter saved", "To: sales", "Add a star")
	_, page = f.post("/settings/filters/remove", url.Values{"id": {"1"}})
	contains(t, page, "You have no filters yet")
	if r, _ := f.get("/settings/filters/1"); r.StatusCode != http.StatusNotFound {
		t.Errorf("deleted filter: %s", r.Status)
	}
}

func TestAdminRight(t *testing.T) {
	f := setup(t)
	_, page := f.post("/admin/accounts/admin", url.Values{"address": {"sales@example.org"}, "admin": {"no"}})
	contains(t, page, "cannot take this right from yourself")
	_, page = f.post("/admin/accounts/admin", url.Values{"address": {"ben@example.org"}, "admin": {"yes"}})
	contains(t, page, "Now an administrator", "Take admin right")
	f.client = f.login("ben@example.org")
	_, page = f.post("/admin/accounts/admin", url.Values{"address": {"ann@example.org"}, "admin": {"no"}})
	contains(t, page, "No longer an administrator")
	f.client = f.login("ann@example.org")
	if r, _ := f.get("/admin"); r.StatusCode != http.StatusNotFound {
		t.Errorf("after losing the right: %s", r.Status)
	}
}
