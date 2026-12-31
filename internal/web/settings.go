package web

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/infoma-tech/holub/internal/address"
	"github.com/infoma-tech/holub/internal/discovery"
	"github.com/infoma-tech/holub/internal/store"
)

func (r *request) settings() error {
	return r.page(tr(r.ctx, "Settings", "Налаштування"), profilePage(r.user))
}

func (r *request) saveProfile() error {
	language := r.PostFormValue("language")
	if language != "uk" && language != "en" {
		language = ""
	}
	name := strings.Join(strings.Fields(r.PostFormValue("name")), " ")
	if err := r.h.Store.SetProfile(r.ctx, r.user.ID, name, language); err != nil {
		return err
	}
	r.ctx = withPreferences(r.ctx, r.Request, language)
	return r.done("/settings", tr(r.ctx, "Saved", "Збережено"))
}

func (r *request) savePassword() error {
	if !r.h.tries.allow(r.user.Address, time.Now()) {
		return r.refuse("/settings", tr(r.ctx, "Too many attempts. Wait a few minutes.", "Забагато спроб. Зачекайте кілька хвилин."))
	}
	r.h.logins <- struct{}{}
	defer func() { <-r.h.logins }()
	_, err := r.h.Store.WebLogin(r.ctx, r.user.Address, r.PostFormValue("current"))
	if errors.Is(err, store.ErrLogin) {
		return r.refuse("/settings", tr(r.ctx, "The current password is wrong.", "Поточний пароль неправильний."))
	} else if err != nil {
		return err
	}
	r.h.tries.forget(r.user.Address)
	err = r.h.Store.SetWebPassword(r.ctx, r.user.ID, r.PostFormValue("new"))
	if errors.Is(err, store.ErrShortPassword) {
		return r.refuse("/settings", tr(r.ctx, "The password needs at least 10 characters.", "Пароль має містити щонайменше 10 символів."))
	} else if err != nil {
		return err
	}
	// That ended every session, this one too.
	if err := r.h.startSession(r.w, r.Request, r.user.ID); err != nil {
		return err
	}
	return r.done("/settings", tr(r.ctx, "Password changed. Other browsers are signed out.", "Пароль змінено. В інших браузерах вхід скасовано."))
}

func (r *request) devices() error { return r.showDevices(devicesProps{}) }

func (r *request) showDevices(p devicesProps) error {
	list, err := r.h.Store.Passwords(r.ctx, r.user.Address)
	if err != nil {
		return err
	}
	p.User, p.Hostname, p.Ready, p.Devices = r.user, r.h.Config.Hostname, r.h.Config.TLS.Cert != "", list
	return r.page(tr(r.ctx, "Mail programs", "Поштові програми"), devicesPage(p))
}

func (r *request) addDevice() error {
	const here = "/settings/devices"
	name := strings.Join(strings.Fields(r.PostFormValue("name")), " ")
	if name == "" {
		return r.refuse(here, tr(r.ctx, "Give the device a name.", "Назвіть пристрій."))
	}
	password, err := r.h.Store.AddPassword(r.ctx, r.user.Address, name)
	if errors.Is(err, store.ErrExists) {
		return r.refuse(here, tr(r.ctx, "There is a device with this name already.", "Пристрій із такою назвою вже є."))
	} else if err != nil {
		return err
	}
	account := discovery.Account{Address: r.user.Address, Name: r.user.Name, Password: password}
	p := devicesProps{New: name, Password: password}
	if p.Apple, err = qrCode("https://" + r.Host + "/setup/" + r.h.setups.add(account, time.Now())); err != nil {
		return err
	}
	text, err := discovery.ThunderbirdAccount(r.h.Config.Hostname, account)
	if err != nil {
		return err
	}
	if p.Android, err = qrCode(text); err != nil {
		return err
	}
	r.at, r.still = here, true // the password is shown only once
	return r.showDevices(p)
}

func (r *request) removeDevice() error {
	err := r.h.Store.RemovePassword(r.ctx, r.user.Address, r.PostFormValue("name"))
	return r.after(err, "/settings/devices", tr(r.ctx, "The device can no longer sign in", "Пристрій більше не має доступу"))
}

func (r *request) folders() error {
	list, err := r.mailboxes()
	if err != nil {
		return err
	}
	return r.page(tr(r.ctx, "Folders", "Папки"), foldersPage(list))
}

// newFolder creates a folder from any page and opens it.
func (r *request) newFolder() error {
	path := strings.TrimSpace(r.PostFormValue("name"))
	if in := r.PostFormValue("in"); in != "" {
		path = in + "/" + path
	}
	const here = "/"
	err := r.account.CreateMailbox(r.ctx, path)
	switch {
	case errors.Is(err, store.ErrExists):
		return r.refuse(here, tr(r.ctx, "There is a folder with this name already.", "Папка з такою назвою вже є."))
	case errors.Is(err, store.ErrBadName):
		return r.refuse(here, tr(r.ctx, "A folder cannot have this name.", "Така назва папки не підходить."))
	}
	if err != nil {
		return err
	}
	m, err := r.account.Mailbox(r.ctx, path)
	return r.after(err, fmt.Sprintf("/mail/%d", m.ID), "") // it opens, which says enough
}

// moveFolder puts a folder, with those in it, into another one, and may give it
// a new name.
func (r *request) moveFolder() error {
	here := "/settings/folders"
	if back := r.PostFormValue("back"); strings.HasPrefix(back, "/mail/") {
		here = back
	}
	list, err := r.mailboxes()
	if err != nil {
		return err
	}
	find := func(path string) (mailbox, bool) {
		i := slices.IndexFunc(list, func(m mailbox) bool { return m.Path == path })
		if i < 0 {
			return mailbox{}, false
		}
		return list[i], true
	}
	m, ok := find(r.PostFormValue("path"))
	if !ok || m.Role != "" {
		return errNotFound
	}
	_, to := cutLast(m.Path)
	if name := strings.TrimSpace(r.PostFormValue("name")); name != "" {
		to = name
	}
	if in := r.PostFormValue("in"); in != "" {
		if around, ok := find(in); !ok || !around.holds() {
			return errNotFound
		}
		to = in + "/" + to
	}
	if to == m.Path {
		return r.done(here, "")
	}
	err = r.account.RenameMailbox(r.ctx, m.Path, to)
	switch {
	case errors.Is(err, store.ErrExists):
		return r.refuse(here, tr(r.ctx, "There is a folder with this name already.", "Папка з такою назвою вже є."))
	case errors.Is(err, store.ErrBadName):
		return r.refuse(here, tr(r.ctx, "The folder cannot have this name or be inside itself.", "Така назва не підходить, або папка опинилася б у самій собі."))
	}
	return r.after(err, here, tr(r.ctx, "Folder changed", "Папку змінено"))
}

func (r *request) removeFolder() error {
	path, here := r.PostFormValue("path"), "/settings/folders"
	list, err := r.mailboxes()
	if err != nil {
		return err
	}
	if back := r.PostFormValue("back"); len(back) > 1 && back[0] == '/' && back[1] != '/' && back[1] != '\\' { // from the tree, and never to another site
		here = back
	}
	err = r.account.DeleteMailboxTree(r.ctx, path)
	if errors.Is(err, store.ErrProtected) {
		return r.refuse(here, tr(r.ctx, "There is a system folder in this one, such as Archive. Move that one out first.", "Усередині є системна папка, наприклад «Архів». Спершу перенесіть її звідси."))
	}
	for _, m := range list {
		if at := "/mail/" + m.id(); (m.Path == path || strings.HasPrefix(m.Path, path+"/")) && (here == at || strings.HasPrefix(here, at+"/") || strings.HasPrefix(here, at+"?")) {
			here = "/" // the open folder is gone
		}
	}
	return r.after(err, here, tr(r.ctx, "Folder deleted", "Папку видалено"))
}

func (r *request) accounts() error { return r.showAccounts("", "") }

func (r *request) showAccounts(address, password string) error {
	list, err := r.h.Store.Users(r.ctx)
	if err != nil {
		return err
	}
	domains, err := r.h.Store.Domains(r.ctx)
	if err != nil {
		return err
	}
	p := accountsProps{Domains: domains, New: address, Password: password, Me: r.user.ID}
	for _, u := range list {
		account, release, err := r.h.Store.Account(r.ctx, u.ID)
		if err != nil {
			return err
		}
		usage, err := account.Usage(r.ctx)
		release()
		if err != nil {
			return err
		}
		p.Users = append(p.Users, userRow{User: u, Usage: usage})
	}
	return r.page(tr(r.ctx, "Accounts", "Скриньки"), accountsPage(p))
}

// setAdmin gives or takes the right to administer the server. Nobody can take
// their own, so there is always someone left who has it.
func (r *request) setAdmin() error {
	addr, admin := r.PostFormValue("address"), r.PostFormValue("admin") == "yes"
	if !admin && slices.Contains(r.user.Addresses, addr) {
		return r.refuse("/admin", tr(r.ctx, "You cannot take this right from yourself.", "Забрати це право в себе не можна."))
	}
	message := tr(r.ctx, "No longer an administrator: ", "Більше не адміністратор: ")
	if admin {
		message = tr(r.ctx, "Now an administrator: ", "Тепер адміністратор: ")
	}
	err := r.h.Store.SetAdmin(r.ctx, addr, admin)
	if text, ok := r.explain(err); ok {
		return r.refuse("/admin", text)
	}
	return r.after(err, "/admin", message+addr)
}

// explain turns what is wrong with an address or a domain into words.
func (r *request) explain(err error) (string, bool) {
	switch {
	case errors.Is(err, address.ErrInvalid):
		return tr(r.ctx, "This is not a valid address or domain.", "Це не схоже на адресу або домен."), true
	case errors.Is(err, store.ErrNoDomain):
		return tr(r.ctx, "Add the domain first.", "Спершу додайте домен."), true
	case errors.Is(err, store.ErrExists):
		return tr(r.ctx, "This exists already.", "Таке вже є."), true
	case errors.Is(err, store.ErrNoAddress):
		return tr(r.ctx, "There is no such address.", "Такої адреси немає."), true
	}
	return "", false
}

// addressField returns an address whose domain may be in a field of its own.
func (r *request) addressField(name string) string {
	addr := strings.TrimSpace(r.PostFormValue(name))
	if domain := r.PostFormValue("domain"); domain != "" && !strings.Contains(addr, "@") {
		addr += "@" + domain
	}
	return addr
}

func (r *request) addAccount() error {
	addr := r.addressField("address")
	if err := r.h.Store.AddAccount(r.ctx, addr); err != nil {
		if text, ok := r.explain(err); ok {
			return r.refuse("/admin", text)
		}
		return err
	}
	if name := strings.Join(strings.Fields(r.PostFormValue("name")), " "); name != "" {
		id, err := r.h.Store.Lookup(r.ctx, addr)
		if err != nil {
			return err
		}
		if err := r.h.Store.SetProfile(r.ctx, id, name, ""); err != nil {
			return err
		}
	}
	return r.resetPassword(addr)
}

func (r *request) resetAccount() error { return r.resetPassword(r.PostFormValue("address")) }

func (r *request) resetPassword(addr string) error {
	password, err := r.h.Store.ResetWebPassword(r.ctx, addr)
	if text, ok := r.explain(err); ok {
		return r.refuse("/admin", text)
	} else if err != nil {
		return err
	}
	r.at, r.still = "/admin", true // the password is shown only once
	return r.showAccounts(addr, password)
}

func (r *request) addAlias() error {
	err := r.h.Store.AddAlias(r.ctx, r.addressField("alias"), r.PostFormValue("address"))
	if text, ok := r.explain(err); ok {
		return r.refuse("/admin", text)
	}
	return r.after(err, "/admin", tr(r.ctx, "Address added", "Адресу додано"))
}

func (r *request) removeAlias() error {
	return r.after(r.h.Store.RemoveAlias(r.ctx, r.PostFormValue("alias")), "/admin", tr(r.ctx, "Address removed", "Адресу прибрано"))
}

func (r *request) domains() error {
	list, err := r.h.Store.Domains(r.ctx)
	if err != nil {
		return err
	}
	p := domainsProps{Domains: list, Open: r.PathValue("domain"), Hostname: r.h.Config.Hostname}
	if p.Open == "" && len(list) > 0 {
		p.Open = list[0]
	}
	if p.Open != "" {
		if !slices.Contains(list, p.Open) {
			return errNotFound
		}
		if p.Records, err = discovery.DNSRecords(r.ctx, r.h.Config, r.h.Store, p.Open); err != nil {
			return err
		}
	}
	return r.page(tr(r.ctx, "Domains", "Домени"), domainsPage(p))
}

func (r *request) addDomain() error {
	domain := strings.TrimSpace(r.PostFormValue("domain"))
	err := r.h.Store.AddDomain(r.ctx, domain)
	if text, ok := r.explain(err); ok {
		return r.refuse("/admin/domains", text)
	} else if err != nil {
		return err
	}
	domain, err = address.ParseDomain(domain)
	return r.after(err, "/admin/domains/"+domain, tr(r.ctx, "Domain added. Now publish its DNS records.", "Домен додано. Тепер опублікуйте його записи DNS."))
}

// queue lists the mail of all accounts that is not delivered yet, and what the
// server did last.
func (r *request) queue() error {
	ids, err := r.h.Store.AccountIDs(r.ctx)
	if err != nil {
		return err
	}
	lines, count := r.h.Journal.Lines() // before the queue, so that no change is missed
	r.log = &count
	var all []queued
	for _, id := range ids {
		account, release, err := r.h.Store.Account(r.ctx, id)
		if err != nil {
			return err
		}
		list, err := account.Outgoing(r.ctx)
		release()
		if err != nil {
			return err
		}
		for _, o := range list {
			all = append(all, queued{Outgoing: o, Account: id})
		}
	}
	return r.page(tr(r.ctx, "Queue and log", "Черга й журнал"), queuePage(all, lines))
}

// changeQueue tries waiting mail again at once, or gives up on it.
func (r *request) changeQueue() error {
	const here = "/admin/queue"
	owner, err := strconv.ParseInt(r.PostFormValue("account"), 10, 64)
	if err != nil {
		return errNotFound
	}
	id, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if err != nil {
		return errNotFound
	}
	if ids, err := r.h.Store.AccountIDs(r.ctx); err != nil {
		return err
	} else if !slices.Contains(ids, owner) {
		return errNotFound
	}
	account, release, err := r.h.Store.Account(r.ctx, owner)
	if err != nil {
		return err
	}
	defer release()
	do, message := account.RetryNow, tr(r.ctx, "Trying again", "Надсилаємо ще раз")
	switch r.PostFormValue("do") {
	case "retry":
	case "cancel":
		do, message = account.CancelDelivery, tr(r.ctx, "Taken out of the queue", "Прибрано з черги")
	default:
		return errNotFound
	}
	ok, err := do(r.ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return r.refuse(here, tr(r.ctx, "This message is being delivered right now, or has left the queue.", "Цей лист саме надсилається або вже вийшов із черги."))
	}
	r.h.Submission.Queued(owner)
	r.h.Log.Info("queue changed by an administrator", "do", r.PostFormValue("do"), "admin", r.user.Address, "account", owner)
	return r.done(here, message)
}
