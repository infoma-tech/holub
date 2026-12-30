package discovery

import (
	"encoding/xml"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/infoma-tech/holub/internal/store"
)

func TestHandler(t *testing.T) {
	st, err := store.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.AddDomain(t.Context(), "example.org"); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	(&Handler{Hostname: "mx.example.org", Store: st, Log: slog.New(slog.DiscardHandler)}).Register(mux)
	for url, want := range map[string]string{
		"http://mta-sts.example.org/.well-known/mta-sts.txt":                    "mx: mx.example.org\r\n",
		"http://mta-sts.example.net/.well-known/mta-sts.txt":                    "",
		"http://example.org/.well-known/mta-sts.txt":                            "",
		"http://autoconfig.example.org/mail/config-v1.1.xml?emailaddress=a@b.c": "<hostname>mx.example.org</hostname>",
		"http://example.org/.well-known/autoconfig/mail/config-v1.1.xml":        "<hostname>mx.example.org</hostname>",
		"http://mx.example.org/apple.mobileconfig?address=a%26b@example.org":    "<string>a&amp;b@example.org</string>",
		"http://mx.example.org/apple.mobileconfig?address=ann@example.net":      "",
		"http://mx.example.org/apple.mobileconfig":                              "",
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		if (w.Code == 200) != (want != "") || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d\n%s", url, w.Code, w.Body)
		}
		if strings.HasPrefix(w.Body.String(), "<?xml") {
			d := xml.NewDecoder(w.Body)
			for {
				if _, err := d.Token(); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					t.Fatalf("%s: %v", url, err)
				}
			}
		}
	}
}

func TestThunderbirdAccount(t *testing.T) {
	got, err := ThunderbirdAccount("mx.example.org", Account{Address: "ann@example.org", Name: "Ann", Password: "secret"})
	want := `[1,[1,1],[0,"mx.example.org",993,3,1,"ann@example.org","","secret"],[[[0,"mx.example.org",465,3,1,"ann@example.org","secret"],["ann@example.org","Ann"]]]]`
	if err != nil || got != want {
		t.Errorf("got %s, %v", got, err)
	}
}
