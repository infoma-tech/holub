package message

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"
)

func TestWriteAndRead(t *testing.T) {
	for _, files := range [][]Attachment{nil, {
		{Name: "звіт, final.pdf", Type: "application/pdf", WriteTo: func(w io.Writer) error { _, err := io.WriteString(w, "%PDF\n\x00"); return err }},
		{Name: "old.eml", Type: "message/rfc822", WriteTo: func(w io.Writer) error { _, err := io.WriteString(w, "Subject: x\r\n\r\n"); return err }},
	}} {
		in := &Message{
			From: []*Address{{Name: "Оля, Київ", Address: "olia@example.org"}}, To: []*Address{{Address: "joe@example.com"}},
			Bcc: []*Address{{Address: "boss@example.com"}}, Subject: "Обід", Date: time.Unix(1700000000, 0), MessageID: "1@example.org",
			References: []string{"a@example.com", "b@example.com"}, Text: "Привіт!\n" + strings.Repeat("довгий ", 100) + "\n.\nFrom here",
		}
		var b bytes.Buffer
		if err := in.Write(&b, files); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ReplaceAll(b.String(), "\r\n", ""), "\n") {
			t.Error("bare line end")
		}
		for line := range strings.Lines(b.String()) {
			if len(line) > 200 {
				t.Errorf("long line %q", line)
			}
		}
		out := Read(bytes.NewReader(b.Bytes()))
		if out.From[0].Name != in.From[0].Name || out.Bcc[0].Address != "boss@example.com" || out.Subject != in.Subject || !out.Date.Equal(in.Date) ||
			out.MessageID != in.MessageID || strings.Join(out.References, " ") != strings.Join(in.References, " ") || strings.TrimSpace(out.Text) != in.Text {
			t.Errorf("got %+v", out)
		}
		if len(out.Parts) != len(files) {
			t.Fatalf("parts %+v", out.Parts)
		}
		for i, p := range out.Parts {
			var want bytes.Buffer
			_ = files[i].WriteTo(&want)
			err := OpenPart(bytes.NewReader(b.Bytes()), p.Index, func(q Part, r io.Reader) error {
				got, err := io.ReadAll(r)
				if q.Name != files[i].Name || !bytes.Equal(got, want.Bytes()) {
					t.Errorf("%+v: %q", q, got)
				}
				return err
			})
			if err != nil || p.Size != int64(want.Len()) {
				t.Errorf("%+v: %v", p, err)
			}
		}
	}
	if OpenPart(strings.NewReader("\r\nx"), 9, nil) == nil {
		t.Error("found a part that is not there")
	}
}

func TestSafeHTML(t *testing.T) {
	parts := func(id string) (string, bool) { return "/part/" + id, id == "logo" }
	for in, want := range map[string]string{
		`<script>alert(1)</script>ok`:                                                    `<body>ok</body>`,
		`<p onclick="x()">a</p>`:                                                         `<p>a</p>`,
		`<a href="javascript:x()">a</a>`:                                                 `<a target="_blank" rel="noopener noreferrer">a</a>`,
		`<a href="https://a.example/" target=_top>a</a>`:                                 `<a href="https://a.example/" target="_blank" rel="noopener noreferrer">a</a>`,
		`<form action="https://evil.example"><p>hi<input></form>b`:                       `<body><div><p>hi</p></div>b</body>`,
		`<svg><a xlink:href="javascript:x()"><script>x</script></svg>c`:                  `<body>c</body>`,
		`<iframe src="https://a.example"></iframe>d`:                                     `<body>d</body>`,
		`<img src="cid:logo"><img src="cid:none">`:                                       `<img src="/part/logo"/><img/>`,
		`<img src="data:text/html,x"><img src="/settings">`:                              `<body><img/><img/></body>`,
		`<blockquote type=cite>old<blockquote type=cite>older</blockquote></blockquote>`: `<details><summary>•••</summary><blockquote type="cite">old<blockquote type="cite">older</blockquote></blockquote></details>`,
	} {
		if got, blocked := SafeHTML(in, false, parts); !strings.Contains(got, want) || blocked {
			t.Errorf("%s:\n got %s (blocked %v)\nwant %s", in, got[strings.Index(got, "<body"):], blocked, want)
		}
	}
	remote := `<head><style>p{color:red}</style></head><img src="https://track.example/1.gif">`
	if got, blocked := SafeHTML(remote, false, parts); !blocked || strings.Contains(got, "track") || !strings.Contains(got, "p{color:red}") {
		t.Errorf("remote picture: %v %s", blocked, got)
	}
	if got, blocked := SafeHTML(remote, true, parts); blocked || !strings.Contains(got, "track") {
		t.Errorf("allowed picture: %v %s", blocked, got)
	}
}

func TestHTMLText(t *testing.T) {
	got := HTMLText(strings.NewReader("<title>no</title><style>p{}</style><p>Hello <b>big</b>\n world&amp;all</p><div>a<br>b</div><script>x</script>"), 1000)
	if got != "Hello big world&all\n\na\nb" {
		t.Errorf("%q", got)
	}
}
