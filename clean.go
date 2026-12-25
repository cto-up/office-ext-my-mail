package main

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/net/idna"
)

const (
	// maxLinks and maxPictures are those of one email; the text of the others
	// stays.
	maxLinks    = 500
	maxPictures = 50
	maxLink     = 2000
)

// cleaned is the HTML of a stranger, written again from what is allowed: no
// address, style, class, id or script is ever in it. What a link or a picture
// leads to is beside it.
type cleaned struct {
	HTML     string
	Text     string
	Links    []link
	Pictures []string
}

type link struct {
	Text    string `json:"text"`
	Address string `json:"address"`
}

// allowed are the elements kept, some under another name.
var allowed = map[atom.Atom]string{
	atom.P: "p", atom.Div: "div", atom.Span: "span", atom.Br: "br", atom.Hr: "hr",
	atom.H1: "h1", atom.H2: "h2", atom.H3: "h3", atom.H4: "h4", atom.H5: "h5", atom.H6: "h6",
	atom.B: "b", atom.Strong: "strong", atom.I: "i", atom.Em: "em", atom.U: "u", atom.S: "s", atom.Strike: "s", atom.Del: "del", atom.Ins: "ins",
	atom.Sub: "sub", atom.Sup: "sup", atom.Small: "small", atom.Blockquote: "blockquote", atom.Pre: "pre", atom.Code: "code",
	atom.Ul: "ul", atom.Ol: "ol", atom.Li: "li", atom.Dl: "dl", atom.Dt: "dt", atom.Dd: "dd",
	atom.Table: "table", atom.Thead: "thead", atom.Tbody: "tbody", atom.Tfoot: "tfoot", atom.Tr: "tr", atom.Td: "td", atom.Th: "th", atom.Caption: "caption",
	atom.Center: "div", atom.Article: "div", atom.Section: "div", atom.Header: "div", atom.Footer: "div", atom.Main: "div", atom.Address: "div",
}

// dropped go with all they hold. Any other element goes and leaves its text.
var dropped = []atom.Atom{
	atom.Head, atom.Script, atom.Style, atom.Title, atom.Template, atom.Noscript, atom.Iframe, atom.Frame, atom.Frameset, atom.Noframes, atom.Object, atom.Embed, atom.Applet,
	atom.Svg, atom.Math, atom.Audio, atom.Video, atom.Canvas, atom.Input, atom.Button, atom.Select, atom.Textarea, atom.Link, atom.Meta, atom.Base, atom.Noembed, atom.Xmp, atom.Plaintext,
}

var newLine = []string{"p", "div", "br", "hr", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote", "pre", "ul", "ol", "li", "dl", "dt", "dd", "table", "tr", "caption"}

var noEnd = []string{"br", "hr"}

type cleaner struct {
	out, text strings.Builder
	cleaned
	inLink bool
	inPre  bool
}

func cleanHTML(raw string) (cleaned, error) {
	// The parser refuses elements nested by the hundreds, so that walk is
	// bounded.
	doc, err := html.Parse(strings.NewReader(clean(raw)))
	if err != nil {
		return cleaned{}, fmt.Errorf("read the HTML of an email: %w", gone)
	}
	var c cleaner
	c.children(doc)
	c.HTML = strings.TrimSpace(c.out.String())
	c.Text = blankLines(c.text.String())
	return c.cleaned, nil
}

func (c *cleaner) children(n *html.Node) {
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		c.walk(child)
	}
}

func (c *cleaner) walk(n *html.Node) {
	switch n.Type {
	case html.DocumentNode:
		c.children(n)
		return
	case html.TextNode:
		c.out.WriteString(html.EscapeString(n.Data))
		if c.inPre {
			c.text.WriteString(n.Data)
		} else {
			c.text.WriteString(spaces.ReplaceAllString(n.Data, " "))
		}
		return
	case html.ElementNode:
	default:
		return
	}
	if n.Namespace != "" || slices.Contains(dropped, n.DataAtom) || unseen(n) {
		return
	}
	switch n.DataAtom {
	case atom.A:
		c.link(n)
		return
	case atom.Img:
		c.picture(n)
		return
	}
	name := allowed[n.DataAtom]
	if name == "" {
		c.children(n)
		return
	}
	c.out.WriteString("<" + name + sizes(n) + ">")
	if slices.Contains(newLine, name) {
		c.text.WriteString("\n")
	}
	if slices.Contains(noEnd, name) {
		return
	}
	was := c.inPre
	c.inPre = was || name == "pre"
	c.children(n)
	c.inPre = was
	c.out.WriteString("</" + name + ">")
	switch {
	case slices.Contains(newLine, name):
		c.text.WriteString("\n")
	case name == "td" || name == "th":
		c.text.WriteString(" ")
	}
}

var spaces = regexp.MustCompile(`[ \t\n\r\f]+`)

// sizes are the only attributes kept: what makes a table read right, and the
// direction of a text.
func sizes(n *html.Node) string {
	var b strings.Builder
	for _, a := range n.Attr {
		switch {
		case (a.Key == "colspan" || a.Key == "rowspan") && (n.DataAtom == atom.Td || n.DataAtom == atom.Th):
			if v, err := strconv.Atoi(strings.TrimSpace(a.Val)); err == nil && v > 1 && v <= 100 {
				fmt.Fprintf(&b, ` %s="%d"`, a.Key, v)
			}
		case a.Key == "dir" && slices.Contains([]string{"ltr", "rtl"}, strings.ToLower(a.Val)):
			fmt.Fprintf(&b, ` dir="%s"`, strings.ToLower(a.Val))
		}
	}
	return b.String()
}

var hides = regexp.MustCompile(`(?i)(display:none|visibility:hidden|mso-hide:all|(^|;)(font-size|max-height|max-width|height|width|line-height|opacity):0(px|pt|em|rem|%)?(!important)?(;|$))`)

// unseen is what a mail program would not show: a text for filters, or for an
// AI agent alone.
func unseen(n *html.Node) bool {
	for _, a := range n.Attr {
		if a.Key == "hidden" || a.Key == "style" && hides.MatchString(spaces.ReplaceAllString(a.Val, "")) {
			return true
		}
	}
	return false
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return strings.TrimSpace(a.Val)
		}
	}
	return ""
}

func (c *cleaner) link(n *html.Node) {
	to, ok := safeLink(attr(n, "href"))
	if !ok || c.inLink || len(c.Links) == maxLinks {
		c.children(n)
		return
	}
	at := len(c.Links)
	c.Links = append(c.Links, link{Address: to})
	fmt.Fprintf(&c.out, `<a data-link="%d">`, at)
	from := c.text.Len()
	c.inLink = true
	c.children(n)
	c.inLink = false
	c.out.WriteString("</a>")
	text := oneLine(c.text.String()[from:], 200)
	c.Links[at].Text = text
	if shown := strings.TrimPrefix(to, "mailto:"); text != shown {
		c.text.WriteString(" (" + shown + ")")
	}
}

// safeLink is an address a person may open, its host written so that no letter
// passes for another.
func safeLink(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		host, err := idna.Lookup.ToASCII(u.Hostname())
		if err != nil || host == "" || strings.ContainsAny(host, `/\@%`) {
			return "", false
		}
		if port := u.Port(); port != "" {
			host += ":" + port
		}
		u.Host = host
	case "mailto":
		if !strings.Contains(u.Opaque, "@") {
			return "", false
		}
	default:
		return "", false
	}
	to := u.String()
	return to, len(to) <= maxLink
}

// picture leaves its place. One of a single point is there to know who reads.
func (c *cleaner) picture(n *html.Node) {
	width, height := pixels(n, "width"), pixels(n, "height")
	if width >= 0 && width <= 2 || height >= 0 && height <= 2 {
		return
	}
	alt := oneLine(attr(n, "alt"), 200)
	from, ok := pictureFrom(attr(n, "src"))
	if !ok || len(c.Pictures) == maxPictures {
		if alt != "" {
			c.out.WriteString("<span>" + html.EscapeString(alt) + "</span>")
			c.text.WriteString(alt)
		}
		return
	}
	fmt.Fprintf(&c.out, `<img data-picture="%d" alt="%s"`, len(c.Pictures), html.EscapeString(alt))
	if width > 0 {
		fmt.Fprintf(&c.out, ` width="%d"`, min(width, 2000))
	}
	if height > 0 {
		fmt.Fprintf(&c.out, ` height="%d"`, min(height, 4000))
	}
	c.out.WriteString(">")
	c.text.WriteString(alt)
	c.Pictures = append(c.Pictures, from)
}

func pixels(n *html.Node, key string) int {
	v, err := strconv.Atoi(strings.TrimSuffix(strings.ToLower(attr(n, key)), "px"))
	if err != nil {
		return -1
	}
	return v
}

// pictureFrom is cid:… for a file of the email, or an https address.
func pictureFrom(src string) (string, bool) {
	if len(src) > 4 && strings.EqualFold(src[:4], "cid:") && len(src) <= maxLink {
		id, err := url.PathUnescape(src[4:])
		return "cid:" + id, err == nil
	}
	to, ok := safeLink(src)
	if !ok || strings.HasPrefix(to, "mailto:") {
		return "", false
	}
	if rest, plain := strings.CutPrefix(to, "http://"); plain {
		to = "https://" + rest
	}
	return to, true
}

// blankLines trims each line and keeps one empty line at most in a row.
func blankLines(s string) string {
	var out []string
	for line := range strings.Lines(s) {
		line = strings.TrimSpace(line)
		if line == "" && (len(out) == 0 || out[len(out)-1] == "") {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
