package address

import (
	"errors"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	for in, want := range map[string]string{
		"ann@example.org":                        "ann@example.org",
		"Ann.B+x=y@EXAMPLE.org.":                 "Ann.B+x=y@example.org",
		"a..b.@example.org":                      "a..b.@example.org",
		"ann@Пошта.example":                      "ann@xn--80a1acn3a.example",
		"":                                       "",
		"ann":                                    "",
		"@example.org":                           "",
		"ann@":                                   "",
		"a b@example.org":                        "",
		"a@b@example.org":                        "",
		`"a"@example.org`:                        "",
		"a\r\nX: y@example.org":                  "",
		"анна@example.org":                       "",
		"ann@exa mple.org":                       "",
		"ann@example..org":                       "",
		"ann@example.org\r\nX: y":                "",
		"ann@[192.0.2.1]":                        "",
		"ann@192.0.2.1":                          "",
		strings.Repeat("a", 65) + "@example.org": "",
	} {
		got, err := Parse(in)
		if got.String() != want || (want == "") != errors.Is(err, ErrInvalid) {
			t.Errorf("Parse(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}
