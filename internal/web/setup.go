package web

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"

	"github.com/infoma-tech/holub/internal/discovery"
)

// setupTime is how long a phone may fetch its settings.
const setupTime = 10 * time.Minute

// setups are links that give a new device its settings with the password. They
// are only in memory, because the store knows no password.
type setups struct {
	mu   sync.Mutex
	open map[string]newDevice
}

type newDevice struct {
	account discovery.Account
	until   time.Time
}

func (s *setups) add(account discovery.Account, now time.Time) (token string) {
	token = strings.ToLower(rand.Text())
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open == nil {
		s.open = map[string]newDevice{}
	}
	for t, old := range s.open {
		if now.After(old.until) {
			delete(s.open, t)
		}
	}
	s.open[token] = newDevice{account, now.Add(setupTime)}
	return token
}

// get does not use the link up: phones fetch it once to look and once to load.
func (s *setups) get(token string, now time.Time) (newDevice, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	found, ok := s.open[token]
	return found, ok && now.Before(found.until)
}

// setup needs no login, as the phone has none.
func (h *Handler) setup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s, ok := h.setups.get(r.PathValue("token"), time.Now())
	if !ok {
		ctx := withPreferences(r.Context(), r, "")
		http.Error(w, tr(ctx, "This link is no longer valid. Add the device again to get a new one.", "Це посилання вже не діє. Додайте пристрій ще раз, щоб отримати нове."), http.StatusNotFound)
		return
	}
	h.Log.Info("device settings fetched", "user", s.account.Address)
	discovery.WriteProfile(w, h.Config.Hostname, s.account)
}

// qrPicture is a QR code as the path of an SVG image.
type qrPicture struct {
	size int
	path string
}

const quietZone = 4 // empty modules around the code, as the standard asks

func qrCode(text string) (qrPicture, error) {
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		return qrPicture{}, fmt.Errorf("encode qr code: %w", err)
	}
	var b strings.Builder
	for y := range code.Size {
		for x := 0; x < code.Size; x++ {
			start := x
			for x < code.Size && code.Black(x, y) {
				x++
			}
			if x > start {
				fmt.Fprintf(&b, "M%d %dh%dv1h-%dz", start+quietZone, y+quietZone, x-start, x-start)
			}
		}
	}
	return qrPicture{code.Size + 2*quietZone, b.String()}, nil
}

func (q qrPicture) viewBox() string { return fmt.Sprintf("0 0 %d %d", q.size, q.size) }
