package web

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/infoma-tech/holub/internal/store"
)

func (h *Handler) loginPage(w http.ResponseWriter, r *http.Request) {
	h.showLogin(w, r, http.StatusOK, "", "")
}

func (h *Handler) showLogin(w http.ResponseWriter, r *http.Request, status int, address, problem string) {
	ctx := withPreferences(r.Context(), r, "")
	if err := render(ctx, w, status, document(tr(ctx, "Sign in", "Вхід"), loginForm(address, problem))); err != nil {
		h.fail(w, r, err)
	}
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	ctx := withPreferences(r.Context(), r, "")
	address := strings.TrimSpace(r.PostFormValue("address"))
	if !h.tries.allow(address, time.Now()) {
		h.showLogin(w, r, http.StatusTooManyRequests, address, tr(ctx, "Too many attempts. Wait a few minutes.", "Забагато спроб. Зачекайте кілька хвилин."))
		return
	}
	h.logins <- struct{}{}
	id, err := h.Store.WebLogin(ctx, address, r.PostFormValue("password"))
	<-h.logins
	if errors.Is(err, store.ErrLogin) {
		h.Log.Info("web login failed", "user", address)
		h.Metrics.Login("web", false)
		h.showLogin(w, r, http.StatusUnauthorized, address, tr(ctx, "Wrong address or password.", "Неправильна адреса або пароль."))
		return
	} else if err != nil {
		h.fail(w, r, err)
		return
	}
	h.tries.forget(address)
	h.Log.Info("web login", "account", id, "user", address)
	h.Metrics.Login("web", true)
	if err := h.startSession(w, r, id); err != nil {
		h.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (h *Handler) startSession(w http.ResponseWriter, r *http.Request, id int64) error {
	token, expires, err := h.Store.NewSession(r.Context(), id)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", Expires: expires, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	return nil
}

func (r *request) logout() error {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := r.h.Store.EndSession(r.ctx, c.Value); err != nil {
			return err
		}
	}
	http.SetCookie(r.w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true})
	http.Redirect(r.w, r.Request, "/login", http.StatusSeeOther)
	return nil
}

const (
	freeTries = 10 // for one address, then
	tryEvery  = time.Minute
)

// tries slows down the guessing of passwords. It goes by the address that is
// tried, because behind an ingress all clients can look alike.
type tries struct {
	mu   sync.Mutex
	next map[string]time.Time // when the address has all its free tries again
}

func (t *tries) allow(address string, now time.Time) bool {
	address = strings.ToLower(address)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.next == nil || len(t.next) > 10000 {
		for a, at := range t.next {
			if at.Before(now) {
				delete(t.next, a)
			}
		}
		if t.next == nil || len(t.next) > 10000 { // an attack with made-up addresses
			t.next = map[string]time.Time{}
		}
	}
	at := t.next[address]
	if at.Before(now) {
		at = now
	}
	if at = at.Add(tryEvery); at.Sub(now) > freeTries*tryEvery {
		return false
	}
	t.next[address] = at
	return true
}

func (t *tries) forget(address string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.next, strings.ToLower(address))
}
