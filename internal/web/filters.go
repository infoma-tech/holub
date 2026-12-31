package web

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/infoma-tech/ruta"

	"github.com/infoma-tech/holub/internal/store"
)

const filtersAt = "/settings/filters"

func (r *request) filters() error {
	list, err := r.account.Filters(r.ctx)
	if err != nil {
		return err
	}
	boxes, err := r.mailboxes()
	if err != nil {
		return err
	}
	return r.page(tr(r.ctx, "Filters", "Фільтри"), filtersPage(list, boxes))
}

// filter shows the form for a new filter, or for one that exists.
func (r *request) filter() error {
	f := store.MailFilter{Sender: r.FormValue("from")}
	if id := r.PathValue("id"); id != "new" {
		list, err := r.account.Filters(r.ctx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(list, func(f store.MailFilter) bool { return strconv.FormatInt(f.ID, 10) == id })
		if i < 0 {
			return errNotFound
		}
		f = list[i]
	}
	return r.showFilter(f, "")
}

func (r *request) showFilter(f store.MailFilter, problem string) error {
	boxes, err := r.mailboxes()
	if err != nil {
		return err
	}
	return r.page(tr(r.ctx, "Filter", "Фільтр"), filterPage(f, boxes, problem))
}

func (r *request) saveFilter() error {
	number := func(name string) int64 {
		n, _ := strconv.ParseInt(r.PostFormValue(name), 10, 64) // 0 if empty
		return n
	}
	f := store.MailFilter{
		ID: number("id"), Sender: r.PostFormValue("from"), Recipients: r.PostFormValue("to"), Subject: r.PostFormValue("subject"), Body: r.PostFormValue("text"),
		Mailbox: number("folder"), Seen: r.PostFormValue("seen") != "", Flagged: r.PostFormValue("star") != "",
	}
	id, err := r.account.SaveFilter(r.ctx, f)
	switch {
	case errors.Is(err, store.ErrEmptyFilter):
		r.at, r.still = filtersAt+"/new", true
		if f.ID != 0 {
			r.at = fmt.Sprintf("%s/%d", filtersAt, f.ID)
		}
		return r.showFilter(f, tr(r.ctx, "Fill in at least one condition and choose at least one action.", "Заповніть хоча б одну умову й виберіть хоча б одну дію."))
	case errors.Is(err, store.ErrNoFilter), errors.Is(err, store.ErrNoMailbox):
		return r.refuse(filtersAt, tr(r.ctx, "The filter or its folder was deleted meanwhile.", "Фільтр або його папку тим часом видалили."))
	case err != nil:
		return err
	}
	if r.PostFormValue("existing") == "" {
		return r.done(filtersAt, tr(r.ctx, "Filter saved", "Фільтр збережено"))
	}
	n, err := r.account.ApplyFilter(r.ctx, id)
	return r.after(err, filtersAt, tr(r.ctx, "Filter saved. Messages in the inbox that matched: ", "Фільтр збережено. Підійшло листів у «Вхідних»: ")+strconv.Itoa(n))
}

func (r *request) removeFilter() error {
	id, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if err != nil {
		return errNotFound
	}
	return r.after(r.account.DeleteFilter(r.ctx, id), filtersAt, tr(r.ctx, "Filter deleted", "Фільтр видалено"))
}

// filterFolders are the mailboxes that a filter can use. Received mail has no
// place among drafts and sent mail.
func filterFolders(ctx context.Context, list []mailbox) []ruta.Option {
	out := []ruta.Option{{Value: "", Label: tr(ctx, "Leave it in the inbox", "Залишити у «Вхідних»")}}
	for _, m := range list {
		if m.Role != store.Inbox && m.Role != store.Drafts && m.Role != store.Sent {
			out = append(out, ruta.Option{Value: m.id(), Label: m.title(ctx)})
		}
	}
	return out
}

func filterConditions(ctx context.Context, f store.MailFilter) string {
	var out []string
	for _, c := range [][2]string{
		{tr(ctx, "from", "від"), f.Sender}, {tr(ctx, "to", "кому"), f.Recipients},
		{tr(ctx, "subject", "тема"), f.Subject}, {tr(ctx, "text", "текст"), f.Body},
	} {
		if c[1] != "" {
			out = append(out, c[0]+": "+c[1])
		}
	}
	return upperFirst(strings.Join(out, ", "))
}

func filterActions(ctx context.Context, f store.MailFilter, list []mailbox) string {
	var out []string
	for _, m := range list {
		if m.ID == f.Mailbox {
			out = append(out, tr(ctx, "to the folder ", "у папку ")+m.title(ctx))
		}
	}
	if f.Seen {
		out = append(out, tr(ctx, "mark as read", "позначити прочитаним"))
	}
	if f.Flagged {
		out = append(out, tr(ctx, "add a star", "додати зірочку"))
	}
	if len(out) == 0 {
		return tr(ctx, "Does nothing: its folder was deleted", "Нічого не робить: папку видалено")
	}
	return upperFirst(strings.Join(out, ", "))
}

func upperFirst(s string) string {
	first := []rune(s)
	if len(first) == 0 {
		return s
	}
	return strings.ToUpper(string(first[:1])) + string(first[1:])
}
