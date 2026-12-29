package message

import (
	"io"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// blocks start on a line of their own.
var blocks = []atom.Atom{atom.P, atom.Div, atom.Br, atom.Tr, atom.Li, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6,
	atom.Blockquote, atom.Pre, atom.Table, atom.Ul, atom.Ol, atom.Hr, atom.Section, atom.Article}

// HTMLText returns the visible text of an HTML document, up to about limit
// bytes.
func HTMLText(r io.Reader, limit int) string {
	var b strings.Builder
	z := html.NewTokenizer(io.LimitReader(r, int64(4*max(0, limit))))
	hidden := atom.Atom(0)
	for b.Len() < limit {
		kind := z.Next()
		if kind == html.ErrorToken {
			break
		}
		t := z.Token()
		switch kind {
		case html.StartTagToken, html.SelfClosingTagToken:
			if hidden == 0 && kind == html.StartTagToken && slices.Contains([]atom.Atom{atom.Style, atom.Script, atom.Title}, t.DataAtom) {
				hidden = t.DataAtom
			}
			if slices.Contains(blocks, t.DataAtom) {
				b.WriteByte('\n')
			} else if t.DataAtom == atom.Td {
				b.WriteByte(' ')
			}
		case html.EndTagToken:
			if t.DataAtom == hidden {
				hidden = 0
			}
			if t.DataAtom == atom.P {
				b.WriteByte('\n')
			}
		case html.TextToken:
			if hidden != 0 {
				continue
			}
			// Line ends in the source mean nothing, those of tags do.
			text := strings.Join(strings.Fields(t.Data), " ")
			if text != "" && strings.TrimLeft(t.Data, " \t\r\n") != t.Data {
				text = " " + text
			}
			if text != "" && strings.TrimRight(t.Data, " \t\r\n") != t.Data || text == "" && t.Data != "" {
				text += " "
			}
			b.WriteString(text)
		}
	}
	var lines []string
	for line := range strings.Lines(b.String()) {
		line = strings.Join(strings.Fields(line), " ")
		if line != "" || len(lines) > 0 && lines[len(lines)-1] != "" {
			lines = append(lines, line)
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// removed elements run code, load documents, or act for the reader.
var removed = []atom.Atom{atom.Script, atom.Iframe, atom.Frame, atom.Frameset, atom.Object, atom.Embed, atom.Applet, atom.Base, atom.Link, atom.Meta,
	atom.Input, atom.Button, atom.Select, atom.Textarea, atom.Template, atom.Noscript, atom.Svg, atom.Math, atom.Audio, atom.Video, atom.Title}

// SafeHTML returns a document made from the HTML of a message. It still has
// styles from strangers, so it must be shown in a sandbox where no scripts run.
// That sandbox is what protects the reader; removing the dangerous parts here is
// the second line, for a browser that does not know it.
//
// Pictures inside the message get their address from part. Pictures elsewhere
// would tell the sender when the mail was read, so without remote they stay out,
// and blocked says so.
func SafeHTML(source string, remote bool, part func(contentID string) (address string, ok bool)) (doc string, blocked bool) {
	root, err := html.Parse(strings.NewReader(source))
	if err != nil {
		return "", false
	}
	c := cleaner{remote: remote, part: part}
	c.children(root)
	var body, head strings.Builder
	var find func(*html.Node)
	find = func(n *html.Node) {
		for child := range n.ChildNodes() {
			switch child.DataAtom {
			case atom.Head:
				for style := range child.ChildNodes() {
					if style.DataAtom == atom.Style {
						_ = html.Render(&head, style)
					}
				}
			case atom.Body:
				_ = html.Render(&body, child)
			default:
				find(child)
			}
		}
	}
	find(root)
	state := ""
	if c.blocked {
		state = ` data-blocked="1"`
	}
	return `<!DOCTYPE html><html` + state + `><head><meta charset="utf-8"><meta name="viewport" content="width=device-width">` +
		`<style>html{color-scheme:light;background:#fff}body{margin:0;padding:16px;font:14px/1.5 system-ui,sans-serif;overflow-wrap:break-word}` +
		`img{max-width:100%}summary{cursor:pointer;color:#666;width:fit-content;padding:0 8px;border-radius:4px;background:#eee;list-style:none}</style>` +
		head.String() + `</head>` + body.String() + `</html>`, c.blocked
}

type cleaner struct {
	remote  bool
	blocked bool
	quoted  bool // inside a folded quotation
	part    func(string) (string, bool)
}

func (c *cleaner) children(n *html.Node) {
	for child := n.FirstChild; child != nil; {
		next := child.NextSibling
		c.node(n, child)
		child = next
	}
}

func (c *cleaner) node(parent, n *html.Node) {
	switch {
	case n.Type == html.CommentNode || slices.Contains(removed, n.DataAtom) || n.Namespace != "":
		parent.RemoveChild(n)
		return
	case n.Type != html.ElementNode:
		return
	}
	if n.DataAtom == atom.Form { // it can contain the whole message
		n.DataAtom, n.Data, n.Attr = atom.Div, "div", nil
	}
	c.attributes(n)
	fold := !c.quoted && isQuote(n)
	if fold {
		c.quoted = true
	}
	c.children(n)
	if fold {
		c.quoted = false
		details := &html.Node{Type: html.ElementNode, Data: "details", DataAtom: atom.Details}
		summary := &html.Node{Type: html.ElementNode, Data: "summary", DataAtom: atom.Summary}
		summary.AppendChild(&html.Node{Type: html.TextNode, Data: "•••"})
		details.AppendChild(summary)
		parent.InsertBefore(details, n)
		parent.RemoveChild(n)
		details.AppendChild(n)
	}
}

// isQuote knows how common programs mark the message that is replied to.
func isQuote(n *html.Node) bool {
	return n.DataAtom == atom.Blockquote && attribute(n, "type") == "cite" ||
		slices.Contains(strings.Fields(attribute(n, "class")), "gmail_quote")
}

func attribute(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func (c *cleaner) attributes(n *html.Node) {
	kept := n.Attr[:0]
	for _, a := range n.Attr {
		switch key := a.Key; {
		case strings.HasPrefix(key, "on"), key == "srcset", key == "ping", key == "target", key == "rel", key == "srcdoc", key == "formaction":
			continue
		case key == "href" && (n.DataAtom == atom.A || n.DataAtom == atom.Area):
			u, err := url.Parse(strings.TrimSpace(a.Val))
			if err != nil || !slices.Contains([]string{"http", "https", "mailto", "tel"}, u.Scheme) {
				continue
			}
		case key == "src", key == "background", key == "poster", key == "href", key == "data":
			address, ok := c.picture(strings.TrimSpace(a.Val))
			if !ok {
				continue
			}
			a.Val = address
		case key == "style":
			if strings.Contains(strings.ToLower(a.Val), "url(") && !c.remote {
				c.blocked = true
			}
		}
		kept = append(kept, a)
	}
	n.Attr = kept
	if n.DataAtom == atom.A {
		n.Attr = append(n.Attr, html.Attribute{Key: "target", Val: "_blank"}, html.Attribute{Key: "rel", Val: "noopener noreferrer"})
	}
}

func (c *cleaner) picture(address string) (string, bool) {
	u, err := url.Parse(address)
	if err != nil {
		return "", false
	}
	switch u.Scheme {
	case "cid":
		return c.part(u.Opaque)
	case "data":
		return address, strings.HasPrefix(strings.ToLower(address), "data:image/")
	case "http", "https":
		if !c.remote {
			c.blocked = true
		}
		return address, c.remote
	}
	return "", false
}
