package web

import (
	"context"
	"fmt"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/infoma-tech/ruta"
)

type zoneKey struct{}

// withPreferences puts the language and the time zone of the user into the
// context. The language is the chosen one, or what the browser asks for.
func withPreferences(ctx context.Context, r *http.Request, language string) context.Context {
	if language == "" {
		// The first language that we have wins; browsers list them by preference.
		for tag := range strings.SplitSeq(strings.ToLower(r.Header.Get("Accept-Language")), ",") {
			tag = strings.TrimSpace(tag)
			if strings.HasPrefix(tag, "uk") || strings.HasPrefix(tag, "en") {
				language = tag[:2]
				break
			}
		}
	}
	locale := ruta.English
	if language == "uk" {
		locale = ruta.Ukrainian
	}
	ctx = ruta.WithLocale(ctx, locale)
	if c, err := r.Cookie(zoneCookie); err == nil {
		if zone, err := time.LoadLocation(c.Value); err == nil {
			ctx = context.WithValue(ctx, zoneKey{}, zone)
		}
	}
	return ctx
}

// tr picks the text in the user's language.
func tr(ctx context.Context, english, ukrainian string) string {
	if ruta.LocaleFrom(ctx).Lang == "uk" {
		return ukrainian
	}
	return english
}

func local(ctx context.Context, t time.Time) time.Time {
	if zone, ok := ctx.Value(zoneKey{}).(*time.Location); ok {
		return t.In(zone)
	}
	return t.UTC()
}

var months = strings.Fields("січ лют бер кві тра чер лип сер вер жов лис гру")

// shortTime is for lists: the time today, the day this year, or else the date.
func shortTime(ctx context.Context, t time.Time) string {
	t = local(ctx, t)
	now := local(ctx, time.Now())
	switch {
	case t.Year() == now.Year() && t.YearDay() == now.YearDay():
		return t.Format("15:04")
	case t.Year() == now.Year():
		return tr(ctx, t.Format("Jan 2"), fmt.Sprintf("%d %s", t.Day(), months[t.Month()-1]))
	}
	return t.Format("02.01.2006")
}

func longTime(ctx context.Context, t time.Time) string {
	t = local(ctx, t)
	return tr(ctx, t.Format("Jan 2, 2006, 15:04"), fmt.Sprintf("%d %s %d, %s", t.Day(), months[t.Month()-1], t.Year(), t.Format("15:04")))
}

func size(n int64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%d KB", n>>10)
	}
	if n < 1<<30 {
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}

// people reads addresses from a header as the store keeps it, already decoded.
func people(header string) []*mail.Address {
	list, err := mail.ParseAddressList(header)
	if err != nil && strings.TrimSpace(header) != "" {
		// A name with unusual characters: show it as it is.
		name, rest, ok := strings.Cut(header, "<")
		if address, _, closed := strings.Cut(rest, ">"); ok && closed {
			return []*mail.Address{{Name: strings.Trim(name, "\" "), Address: address}}
		}
		return []*mail.Address{{Address: header}}
	}
	return list
}

// name is what to call someone: the name, or what stands before the @.
func name(a *mail.Address) string {
	if a.Name != "" {
		return a.Name
	}
	local, _, _ := strings.Cut(a.Address, "@")
	return local
}

// written is how an address stands in the fields of the composer.
func written(a *mail.Address) string {
	if a.Name == "" {
		return a.Address
	}
	// The field splits what is typed at these, and nobody misses them in a name.
	return strings.NewReplacer(",", "", ";", "", "<", "", ">", "", `"`, "").Replace(a.Name) + " <" + a.Address + ">"
}
