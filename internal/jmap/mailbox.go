package jmap

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/infoma-tech/holub/internal/store"
)

// order is how clients list the mailboxes that have a role. Others come after.
var order = []store.Role{store.Inbox, store.Drafts, store.Sent, store.Archive, store.Junk, store.Trash}

// parent splits a path. INBOX has a nicer name in JMAP.
func splitPath(m store.Mailbox) (parent, name string) {
	if i := strings.LastIndexByte(m.Path, '/'); i >= 0 {
		return m.Path[:i], m.Path[i+1:]
	}
	if m.Role == store.Inbox {
		return "", "Inbox"
	}
	return "", m.Path
}

func (s *session) mailboxes() ([]map[string]any, error) {
	list, err := s.account.Mailboxes(s.ctx)
	if err != nil {
		return nil, err
	}
	counts, err := s.account.Counts(s.ctx)
	if err != nil {
		return nil, err
	}
	ids := map[string]string{}
	for _, m := range list {
		ids[m.Path] = id('b', m.ID)
	}
	var out []map[string]any
	for _, m := range list {
		parent, name := splitPath(m)
		c := counts[m.ID]
		o := map[string]any{
			"id": id('b', m.ID), "name": name, "parentId": nil, "role": nil, "sortOrder": len(order), "isSubscribed": m.Subscribed,
			"totalEmails": c.Messages, "unreadEmails": c.Unread, "totalThreads": c.Threads, "unreadThreads": c.UnreadThreads,
			"myRights": map[string]bool{"mayReadItems": true, "mayAddItems": true, "mayRemoveItems": true, "maySetSeen": true, "maySetKeywords": true,
				"mayCreateChild": true, "mayRename": m.Role == "", "mayDelete": m.Role == "", "maySubmit": true},
		}
		if parent != "" {
			o["parentId"] = ids[parent]
		}
		if m.Role != "" {
			o["role"], o["sortOrder"] = m.Role, slices.Index(order, m.Role)
		}
		out = append(out, o)
	}
	return out, nil
}

func (s *session) mailboxGet(args getArgs) (any, error) {
	state, err := s.state()
	if err != nil {
		return nil, err
	}
	all, err := s.mailboxes()
	if err != nil {
		return nil, err
	}
	return s.pick(state, all, args)
}

// pick answers a /get out of a list of all objects.
func (s *session) pick(state string, all []map[string]any, args getArgs) (any, error) {
	var list []map[string]any
	var missing []string
	wanted := args.IDs
	if wanted == nil {
		for _, o := range all {
			wanted = append(wanted, o["id"].(string))
		}
	}
	slices.Sort(wanted)
	for _, name := range slices.Compact(wanted) {
		i := slices.IndexFunc(all, func(o map[string]any) bool { return o["id"] == s.known(name) })
		if i < 0 {
			missing = append(missing, name)
			continue
		}
		o, err := choose(all[i], args.Properties)
		if err != nil {
			return nil, err
		}
		list = append(list, o)
	}
	return s.got(state, list, missing), nil
}

func (s *session) mailboxChanges(args changesArgs) (any, error) {
	ids, err := s.account.Mailboxes(s.ctx)
	if err != nil {
		return nil, err
	}
	messages, mailboxes := false, false
	out, err := s.changed(args, func(e store.LogEntry) (string, bool, bool, error) {
		if !e.Mailbox {
			messages = true
			return "", false, false, nil
		}
		mailboxes = true
		return id('b', e.Object), e.Action == "create", e.Exists, nil
	})
	if err != nil {
		return nil, err
	}
	result := struct {
		changes
		UpdatedProperties []string `json:"updatedProperties"`
	}{changes: out}
	// The log does not tell where a message was before. So with a change to any
	// message, the counts of every mailbox may be new.
	if messages {
		for _, m := range ids {
			if name := id('b', m.ID); !slices.Contains(out.Created, name) && !slices.Contains(out.Updated, name) {
				result.Updated = append(result.Updated, name)
			}
		}
		if !mailboxes {
			result.UpdatedProperties = []string{"totalEmails", "unreadEmails", "totalThreads", "unreadThreads"}
		}
	}
	return result, nil
}

type comparator struct {
	Property    string `json:"property"`
	IsAscending *bool  `json:"isAscending"`
	Collation   string `json:"collation"`
	Keyword     string `json:"keyword"`
}

func (c comparator) descending() bool { return c.IsAscending != nil && !*c.IsAscending }

type queryArgs struct {
	AccountID      string          `json:"accountId"`
	Filter         json.RawMessage `json:"filter"`
	Sort           []comparator    `json:"sort"`
	Position       int             `json:"position"`
	Anchor         *string         `json:"anchor"`
	AnchorOffset   int             `json:"anchorOffset"`
	Limit          *int            `json:"limit"`
	CalculateTotal bool            `json:"calculateTotal"`
}

// page answers a /query with the part of the ids that was asked for.
func (s *session) page(args queryArgs, ids []string) (any, error) {
	from := args.Position
	if args.Anchor != nil {
		i := slices.Index(ids, *args.Anchor)
		if i < 0 {
			return nil, fail("anchorNotFound", "")
		}
		from = max(0, i+args.AnchorOffset)
	} else if from < 0 {
		from = max(0, len(ids)+from)
	}
	const most = 5000
	limit := most
	if args.Limit != nil {
		if *args.Limit < 0 {
			return nil, fail("invalidArguments", "limit is negative")
		}
		limit = min(limit, *args.Limit)
	}
	state, err := s.state()
	if err != nil {
		return nil, err
	}
	out := map[string]any{"accountId": s.accountID(), "queryState": state, "canCalculateChanges": false, "position": from}
	if args.CalculateTotal {
		out["total"] = len(ids)
	}
	if args.Limit == nil || *args.Limit > most {
		out["limit"] = most
	}
	from = min(from, len(ids))
	out["ids"] = append([]string{}, ids[from:min(len(ids), from+limit)]...)
	return out, nil
}

type mailboxQueryArgs struct {
	queryArgs
	SortAsTree   bool `json:"sortAsTree"`
	FilterAsTree bool `json:"filterAsTree"`
}

func (s *session) mailboxQuery(args mailboxQueryArgs) (any, error) {
	if args.SortAsTree || args.FilterAsTree {
		return nil, fail("unsupportedFilter", "sort or filter the tree yourself")
	}
	all, err := s.mailboxes()
	if err != nil {
		return nil, err
	}
	match, err := mailboxFilter(args.Filter)
	if err != nil {
		return nil, err
	}
	all = slices.DeleteFunc(all, func(o map[string]any) bool { return !match(o) })
	for _, c := range args.Sort {
		if c.Property != "sortOrder" && c.Property != "name" {
			return nil, fail("unsupportedSort", "%s", c.Property)
		}
	}
	slices.SortStableFunc(all, func(a, b map[string]any) int {
		for _, c := range args.Sort {
			n := 0
			if c.Property == "name" {
				n = strings.Compare(strings.ToLower(a["name"].(string)), strings.ToLower(b["name"].(string)))
			} else {
				n = a["sortOrder"].(int) - b["sortOrder"].(int)
			}
			if c.descending() {
				n = -n
			}
			if n != 0 {
				return n
			}
		}
		return 0
	})
	ids := []string{}
	for _, o := range all {
		ids = append(ids, o["id"].(string))
	}
	return s.page(args.queryArgs, ids)
}

func mailboxFilter(raw json.RawMessage) (func(map[string]any) bool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return func(map[string]any) bool { return true }, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fail("invalidArguments", "%v", err)
	}
	if _, ok := fields["operator"]; ok {
		return nil, fail("unsupportedFilter", "no operators for mailboxes")
	}
	want := map[string]any{}
	for key, value := range fields {
		var v any
		if err := json.Unmarshal(value, &v); err != nil {
			return nil, fail("invalidArguments", "%v", err)
		}
		if !slices.Contains([]string{"parentId", "name", "role", "hasAnyRole", "isSubscribed"}, key) {
			return nil, fail("unsupportedFilter", "%s", key)
		}
		want[key] = v
	}
	return func(o map[string]any) bool {
		for key, v := range want {
			ok := false
			switch key {
			case "hasAnyRole":
				ok = (o["role"] != nil) == (v == true)
			case "name":
				text, _ := v.(string)
				ok = strings.Contains(strings.ToLower(o["name"].(string)), strings.ToLower(text))
			case "role":
				role, _ := o["role"].(store.Role)
				text, _ := v.(string)
				ok = string(role) == text
			default:
				ok = o[key] == v
			}
			if !ok {
				return false
			}
		}
		return true
	}, nil
}

type mailboxSetArgs struct {
	setArgs
	OnDestroyRemoveEmails bool `json:"onDestroyRemoveEmails"`
}

func (s *session) mailboxSet(args mailboxSetArgs) (any, error) {
	find := func(ref string) (store.Mailbox, error) {
		list, err := s.account.Mailboxes(s.ctx)
		if err != nil {
			return store.Mailbox{}, err
		}
		n := number('b', s.known(ref))
		if i := slices.IndexFunc(list, func(m store.Mailbox) bool { return m.ID == n }); i >= 0 {
			return list[i], nil
		}
		return store.Mailbox{}, store.ErrNoMailbox
	}
	// path joins a name and the id of a parent.
	path := func(parent *string, name string) (string, error) {
		if name == "" || strings.Contains(name, "/") {
			return "", invalid("name", "a name needs a letter and no slash")
		}
		if parent == nil {
			return name, nil
		}
		m, err := find(*parent)
		if err != nil {
			return "", invalid("parentId", "no such mailbox")
		}
		return m.Path + "/" + name, nil
	}
	explain := func(err error) error {
		switch {
		case errors.Is(err, store.ErrExists):
			return invalid("name", "there is a mailbox with this name")
		case errors.Is(err, store.ErrBadName):
			return invalid("name", "a mailbox cannot have this name")
		case errors.Is(err, store.ErrProtected):
			return fail("forbidden", "the server needs this mailbox")
		case errors.Is(err, store.ErrHasChildren):
			return fail("mailboxHasChild", "")
		}
		return err
	}
	return s.set(args.setArgs, s.state, setter{
		create: func(raw json.RawMessage) (map[string]any, error) {
			var in struct {
				Name         string  `json:"name"`
				ParentID     *string `json:"parentId"`
				Role         *string `json:"role"`
				SortOrder    int     `json:"sortOrder"`
				IsSubscribed *bool   `json:"isSubscribed"`
			}
			if err := strict(raw, &in); err != nil {
				return nil, fail("invalidProperties", "%v", err)
			}
			if in.Role != nil {
				return nil, invalid("role", "the mailboxes with a role are there already")
			}
			p, err := path(in.ParentID, in.Name)
			if err != nil {
				return nil, err
			}
			if err := s.account.CreateMailbox(s.ctx, p); err != nil {
				return nil, explain(err)
			}
			if in.IsSubscribed == nil || !*in.IsSubscribed {
				if err := s.account.Subscribe(s.ctx, p, false); err != nil {
					return nil, err
				}
			}
			m, err := s.account.Mailbox(s.ctx, p)
			if err != nil {
				return nil, err
			}
			all, err := s.mailboxes()
			if err != nil {
				return nil, err
			}
			o := all[slices.IndexFunc(all, func(o map[string]any) bool { return o["id"] == id('b', m.ID) })]
			return choose(o, []string{"sortOrder", "totalEmails", "unreadEmails", "totalThreads", "unreadThreads", "myRights", "isSubscribed"})
		},
		update: func(ref string, patch map[string]json.RawMessage) error {
			m, err := find(ref)
			if err != nil {
				return err
			}
			parentPath, name := splitPath(m)
			to, moved := m.Path, false
			subscribed := m.Subscribed
			parent := (*string)(nil)
			if parentPath != "" {
				p, err := s.account.Mailbox(s.ctx, parentPath)
				if err != nil {
					return err
				}
				ref := id('b', p.ID)
				parent = &ref
			}
			for key, value := range patch {
				var err error
				switch key {
				case "name":
					moved, err = true, json.Unmarshal(value, &name)
				case "parentId":
					moved, parent = true, nil
					err = json.Unmarshal(value, &parent)
				case "isSubscribed":
					err = json.Unmarshal(value, &subscribed)
				case "sortOrder": // the order is the server's
				default:
					err = errors.New("cannot be changed")
				}
				if err != nil {
					return invalid(key, "%v", err)
				}
			}
			if moved {
				if to, err = path(parent, name); err != nil {
					return err
				}
				if m.Role == store.Inbox && to == "Inbox" {
					to = m.Path
				}
				if to != m.Path {
					if m.Role != "" {
						return fail("forbidden", "the server needs this mailbox")
					}
					if err := s.account.RenameMailbox(s.ctx, m.Path, to); err != nil {
						return explain(err)
					}
				}
			}
			if subscribed != m.Subscribed {
				return s.account.Subscribe(s.ctx, to, subscribed)
			}
			return nil
		},
		destroy: func(ref string) error {
			m, err := find(ref)
			if err != nil {
				return err
			}
			if !args.OnDestroyRemoveEmails {
				status, err := s.account.MailboxStatus(s.ctx, m.ID)
				if err != nil {
					return err
				} else if status.Messages > 0 {
					return fail("mailboxHasEmail", "")
				}
			}
			return explain(s.account.DeleteMailbox(s.ctx, m.Path))
		},
	})
}
