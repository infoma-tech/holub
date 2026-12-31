// Package web is the web interface: mail, settings and administration.
//
// Every state of the interface has a URL, and the server renders it as a whole
// page. In a page that is already open, app.js asks for the next one with
// Datastar, which changes only what differs. Following a link, the result of an
// action and new mail all go this one way.
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // containers often have no time zones

	"github.com/a-h/templ"
	"github.com/infoma-tech/ruta"

	"github.com/infoma-tech/holub/internal/config"
	"github.com/infoma-tech/holub/internal/discovery"
	"github.com/infoma-tech/holub/internal/jmap"
	"github.com/infoma-tech/holub/internal/journal"
	"github.com/infoma-tech/holub/internal/metrics"
	"github.com/infoma-tech/holub/internal/monitor"
	"github.com/infoma-tech/holub/internal/smtp"
	"github.com/infoma-tech/holub/internal/store"
)

const (
	sessionCookie = "__Host-holub"
	flashCookie   = "__Host-holub-flash"
	zoneCookie    = "holub-zone"
	// maxForm leaves room for the encoding of the largest message.
	maxForm = 60 << 20
	// slowLogins bounds the memory and CPU that password checks take.
	slowLogins = 4
)

//go:embed assets
var assetFiles embed.FS

type Handler struct {
	Config     config.Config
	Store      *store.Store
	Log        *slog.Logger
	Journal    *journal.Journal // what administrators see of the log
	Submission *smtp.Submission
	Metrics    *metrics.Metrics
	Monitor    *monitor.Monitor

	logins chan struct{}
	tries  tries
	setups setups
	// stop ends the event streams, which would otherwise hold up a shutdown.
	stop <-chan struct{}
}

// Server returns a server that is ready to Serve.
func (h *Handler) Server() *http.Server {
	stopping := make(chan struct{})
	h.stop = stopping
	h.logins = make(chan struct{}, slowLogins)
	s := &http.Server{
		Handler:           h.routes(),
		ErrorLog:          slog.NewLogLogger(h.Log.Handler(), slog.LevelInfo),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute, // attachments over a slow line
		WriteTimeout:      5 * time.Minute,
	}
	s.RegisterOnShutdown(sync.OnceFunc(func() { close(stopping) }))
	return s
}

func (h *Handler) routes() http.Handler {
	mux := http.NewServeMux()
	(&discovery.Handler{Hostname: h.Config.Hostname, Store: h.Store, Log: h.Log}).Register(mux)
	(&jmap.Handler{Store: h.Store, Log: h.Log, Submission: h.Submission, Stop: h.stop, Metrics: h.Metrics}).Register(mux)
	mux.Handle(ruta.AssetPrefix, http.StripPrefix(ruta.AssetPrefix, ruta.Assets()))
	mux.HandleFunc("GET /assets/{file}", serveAsset)
	mux.HandleFunc("GET /login", h.loginPage)
	mux.HandleFunc("POST /login", h.login)
	mux.HandleFunc("GET /setup/{token}", h.setup)

	user := func(pattern string, serve func(*request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { h.withUser(w, r, serve) })
	}
	user("POST /logout", (*request).logout)
	user("GET /{$}", (*request).home)
	user("GET /events", (*request).events)
	user("GET /mail/{mailbox}", (*request).mail)
	user("GET /mail/{mailbox}/{thread}", (*request).mail)
	user("POST /mail/{mailbox}", (*request).act)
	user("POST /mail/{mailbox}/{thread}/seen", (*request).seen)
	user("POST /mail/{mailbox}/empty", (*request).empty)
	user("GET /message/{id}/body", (*request).body)
	user("GET /message/{id}/part/{index}", (*request).part)
	user("GET /message/{id}/source", (*request).source)
	user("GET /compose", (*request).compose)
	user("POST /draft", (*request).saveDraft)
	user("POST /draft/discard", (*request).discardDraft)
	user("POST /send", (*request).send)

	user("GET /settings", (*request).settings)
	user("POST /settings/profile", (*request).saveProfile)
	user("POST /settings/password", (*request).savePassword)
	user("GET /settings/devices", (*request).devices)
	user("POST /settings/devices", (*request).addDevice)
	user("POST /settings/devices/remove", (*request).removeDevice)
	user("GET /settings/folders", (*request).folders)
	user("POST /settings/folders/remove", (*request).removeFolder)
	user("GET /settings/filters", (*request).filters)
	user("GET /settings/filters/{id}", (*request).filter)
	user("POST /settings/filters", (*request).saveFilter)
	user("POST /settings/filters/remove", (*request).removeFilter)
	user("POST /folders", (*request).newFolder)
	user("POST /folders/move", (*request).moveFolder)

	admin := func(pattern string, serve func(*request) error) {
		user(pattern, func(r *request) error {
			if !r.user.Admin {
				return errNotFound
			}
			return serve(r)
		})
	}
	admin("GET /admin", (*request).accounts)
	admin("POST /admin/accounts", (*request).addAccount)
	admin("POST /admin/accounts/reset", (*request).resetAccount)
	admin("POST /admin/accounts/admin", (*request).setAdmin)
	admin("POST /admin/aliases", (*request).addAlias)
	admin("POST /admin/aliases/remove", (*request).removeAlias)
	admin("GET /admin/domains", (*request).domains)
	admin("POST /admin/domains", (*request).addDomain)
	admin("GET /admin/domains/{domain}", (*request).domains)
	admin("GET /admin/monitoring", (*request).monitoring)
	admin("POST /admin/monitoring/check", (*request).checkNow)
	admin("GET /admin/queue", (*request).queue)
	admin("POST /admin/queue", (*request).changeQueue)

	// Requests from other sites that change something are refused.
	return h.Metrics.HTTP(secure(http.NewCrossOriginProtection().Handler(http.MaxBytesHandler(mux, maxForm))))
}

// secure sets the headers for every page. Datastar needs unsafe-eval; messages
// get a stricter policy of their own.
func secure(next http.Handler) http.Handler {
	policy := "default-src 'none'; script-src 'self' 'unsafe-eval' " + ruta.ThemeInitCSPHash() +
		"; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; frame-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", policy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// assetURL has a hash of the content, so browsers may keep the file for good.
var assetURL = func() func(string) string {
	urls := map[string]string{}
	files, _ := fs.ReadDir(assetFiles, "assets")
	for _, f := range files {
		b, _ := assetFiles.ReadFile(path.Join("assets", f.Name()))
		sum := sha256.Sum256(b)
		urls[f.Name()] = "/assets/" + f.Name() + "?v=" + hex.EncodeToString(sum[:6])
	}
	return func(name string) string { return urls[name] }
}()

func serveAsset(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeFileFS(w, r, assetFiles, path.Join("assets", r.PathValue("file")))
}

// request is a request of a user who is logged in.
type request struct {
	*http.Request
	h       *Handler
	w       http.ResponseWriter
	ctx     context.Context // has the locale and time zone, and outlives the connection
	user    store.User
	account *store.Account

	at    string // the URL to show, if it is not that of the request
	still bool   // the page must not be loaded again when something changes
	log   *int64 // the count of log lines on the page, if it shows the log
}

var errNotFound = errors.New("not found")

func (h *Handler) withUser(w http.ResponseWriter, r *http.Request, serve func(*request) error) {
	// What the user asked for happens even if they already went on to another page.
	ctx := context.WithoutCancel(r.Context())
	token := ""
	if c, err := r.Cookie(sessionCookie); err == nil {
		token = c.Value
	}
	user, err := h.Store.Session(ctx, token)
	switch {
	case errors.Is(err, store.ErrLogin) && fromApp(r):
		w.WriteHeader(http.StatusUnauthorized) // app.js then loads the page anew
		return
	case errors.Is(err, store.ErrLogin):
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case err == nil:
		var release func()
		req := &request{Request: r, h: h, w: w, ctx: withPreferences(ctx, r, user.Language), user: user}
		if req.account, release, err = h.Store.Account(ctx, user.ID); err == nil {
			defer release()
			err = serve(req)
		}
	}
	if err != nil {
		h.fail(w, r, err)
	}
}

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, errNotFound), errors.Is(err, store.ErrNoMailbox), store.IsGone(err):
		http.Error(w, "Not found", http.StatusNotFound)
	case errors.As(err, &tooLarge):
		http.Error(w, "Too large", http.StatusRequestEntityTooLarge)
	default:
		h.Log.Error("web request", "path", r.URL.Path, "err", err)
		http.Error(w, "Something went wrong. Try again later.", http.StatusInternalServerError)
	}
}

// fromApp tells whether a request comes from an open page and not from the
// address bar.
func fromApp(r *http.Request) bool { return r.Header.Get("Datastar-Request") != "" }

func render(ctx context.Context, w http.ResponseWriter, status int, c templ.Component) error {
	var b bytes.Buffer
	if err := c.Render(ctx, &b); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b.Bytes())
	return nil
}

// pageURL is the address without the parameter that Datastar adds to requests.
func pageURL(u *url.URL) string {
	params := slices.DeleteFunc(strings.Split(u.RawQuery, "&"), func(p string) bool { return p == "" || strings.HasPrefix(p, "datastar=") })
	if len(params) == 0 {
		return u.EscapedPath()
	}
	return u.EscapedPath() + "?" + strings.Join(params, "&")
}

// page shows a page of the interface: the whole document, or for an open page
// only the application in it.
func (r *request) page(title string, content templ.Component) error {
	p := pageProps{Title: title, URL: pageURL(r.URL), User: r.user, Still: r.still, Log: r.log}
	if r.at != "" {
		p.URL = r.at
	}
	var err error
	if p.Mailboxes, err = r.mailboxes(); err != nil {
		return err
	}
	if p.State, err = r.account.State(r.ctx); err != nil {
		return err
	}
	if c, err := r.Cookie(flashCookie); err == nil {
		p.Flash = decodeFlash(c.Value)
		http.SetCookie(r.w, &http.Cookie{Name: flashCookie, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true})
	}
	p.Active = r.PathValue("mailbox")
	p.Search = r.FormValue("q")
	if !fromApp(r.Request) {
		return render(r.ctx, r.w, http.StatusOK, document(title, page(p, content)))
	}
	var b bytes.Buffer
	if err := page(p, content).Render(r.ctx, &b); err != nil {
		return err
	}
	// The toasts and the dialogs around the application stay as they are.
	html := b.String()
	from, to := strings.Index(html, `<div class="r-shell`), strings.Index(html, `<section id="ruta-toasts"`)
	if from < 0 || to < from {
		return errors.New("the application is not where it should be in the page")
	}
	r.w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = r.w.Write([]byte(html[from:to]))
	return nil
}

// done goes to another page after an action, and shows a message there.
func (r *request) done(to, message string) error {
	r.flash(ruta.Success, message)
	http.Redirect(r.w, r.Request, to, http.StatusSeeOther)
	return nil
}

// refuse goes back to a page and shows what was wrong with the input.
func (r *request) refuse(to, message string) error {
	r.flash(ruta.Danger, message)
	http.Redirect(r.w, r.Request, to, http.StatusSeeOther)
	return nil
}

func (r *request) flash(tone ruta.Tone, message string) {
	if message == "" {
		return
	}
	http.SetCookie(r.w, &http.Cookie{Name: flashCookie, Value: hex.EncodeToString([]byte(string(tone) + ":" + message)),
		Path: "/", MaxAge: 60, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

type flash struct{ Tone, Message string }

func decodeFlash(s string) flash {
	b, _ := hex.DecodeString(s)
	tone, message, _ := strings.Cut(string(b), ":")
	return flash{tone, message}
}

// events tells the open page about every change to the account, and
// administrators also about new lines in the log.
func (r *request) events() error {
	changed, stop := r.account.Watch()
	defer stop()
	var logged <-chan struct{} // stays silent for everybody else
	if r.user.Admin {
		var stop func()
		logged, stop = r.h.Journal.Watch()
		defer stop()
	}
	control := http.NewResponseController(r.w)
	r.w.Header().Set("Content-Type", "text/event-stream")
	r.w.Header().Set("X-Accel-Buffering", "no") // nginx would hold the events back
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		state, err := r.account.State(r.ctx)
		if err != nil {
			return err
		}
		// A write to a client that is gone must not block for long.
		_ = control.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprintf(r.w, "data: %d\n\n", state); err != nil {
			return nil
		}
		if r.user.Admin {
			if _, err := fmt.Fprintf(r.w, "event: log\ndata: %d\n\n", r.h.Journal.Count()); err != nil {
				return nil
			}
		}
		if err := control.Flush(); err != nil {
			return nil
		}
		select {
		case <-changed:
			// Mail often comes in groups.
			select {
			case <-time.After(200 * time.Millisecond):
			case <-r.Context().Done():
				return nil
			}
		case <-logged:
			// The queue changes right after the line about it.
			select {
			case <-time.After(300 * time.Millisecond):
			case <-r.Context().Done():
				return nil
			}
		case <-tick.C:
			// The session may have ended meanwhile.
			if c, err := r.Cookie(sessionCookie); err != nil {
				return nil
			} else if user, err := r.h.Store.Session(r.ctx, c.Value); err != nil || user.Admin != r.user.Admin {
				return nil // the page connects again
			}
		case <-r.Context().Done():
			return nil
		case <-r.h.stop:
			return nil
		}
	}
}
