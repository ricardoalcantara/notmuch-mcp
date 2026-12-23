package mail

import (
	"strings"

	"golang.org/x/net/html"
)

// Elements that start on a new line, and those with a blank line around them.
var (
	lineElements = set("address article aside center dd details dialog div dt fieldset figcaption figure footer form " +
		"header hr legend li main nav option section summary tbody tfoot thead tr")
	paragraphElements = set("blockquote dl h1 h2 h3 h4 h5 h6 ol p pre table ul")
	// Their content is not part of what the message shows.
	hiddenElements = set("iframe noembed noframes script style title")
)

func set(names string) map[string]bool {
	m := map[string]bool{}
	for name := range strings.FieldsSeq(names) {
		m[name] = true
	}
	return m
}

// textWriter collapses white space the way a browser does.
type textWriter struct {
	b     strings.Builder
	lines int  // line breaks to write before the next text
	space bool // a space to write before the next text
	item  bool // a list marker was just written; its text goes on the same line
}

func (w *textWriter) breakLine(n int) {
	if !w.item {
		w.lines = max(w.lines, n)
	}
}

func (w *textWriter) write(s string) {
	if w.b.Len() > 0 {
		if w.lines > 0 {
			w.b.WriteString("\n\n"[:min(w.lines, 2)])
		} else if w.space {
			w.b.WriteByte(' ')
		}
	}
	w.lines, w.space, w.item = 0, false, false
	w.b.WriteString(s)
}

func (w *textWriter) text(s string) {
	words := strings.Fields(s)
	if len(words) == 0 {
		w.space = w.space || s != ""
		return
	}
	w.space = w.space || strings.TrimSpace(s[:1]) == "" || strings.HasPrefix(s, "\u00a0")
	w.write(strings.Join(words, " "))
	w.space = strings.TrimSpace(s[len(s)-1:]) == "" || strings.HasSuffix(s, "\u00a0")
}

// HTMLToText converts an HTML body to plain text, without fetching anything.
// The address of each link follows its text, because the two can differ. It
// reads tokens and builds no tree, so deeply nested HTML costs nothing extra.
func HTMLToText(src string) string {
	z := html.NewTokenizer(strings.NewReader(src))
	var w textWriter
	hidden := "" // inside this element
	pre := 0
	href, linkStart := "", 0
	endLink := func() {
		if href == "" {
			return
		}
		shown := strings.TrimSpace(w.b.String()[min(linkStart, w.b.Len()):])
		if shown != href && "mailto:"+shown != href {
			space, lines := w.space, w.lines
			w.space, w.lines = shown != "", 0
			if shown == "" {
				w.space, w.lines = space, lines
			}
			w.write("(" + href + ")")
			w.space, w.lines = space, lines
		}
		href = ""
	}
	for {
		switch z.Next() {
		case html.ErrorToken:
			endLink()
			return w.b.String()
		case html.TextToken:
			if hidden != "" {
				continue
			}
			if s := string(z.Text()); pre > 0 {
				w.write(s)
			} else {
				w.text(s)
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			raw, more := z.TagName()
			name := string(raw)
			attrs := map[string]string{}
			for more {
				var key, value []byte
				key, value, more = z.TagAttr()
				if k := string(key); k == "href" || k == "alt" {
					if _, repeated := attrs[k]; !repeated {
						attrs[k] = string(value)
					}
				}
			}
			switch {
			case hidden != "":
			case hiddenElements[name]:
				hidden = name
			case name == "noscript":
				z.NextIsNotRawText() // it is shown, since scripts never run
			case name == "br":
				w.lines++
			case name == "img":
				if alt := strings.TrimSpace(attrs["alt"]); alt != "" {
					w.text(" [" + alt + "] ")
				}
			case name == "td", name == "th":
				w.space = true
			case name == "a":
				endLink()
				h := strings.Join(strings.Fields(attrs["href"]), "")
				if l := strings.ToLower(h); strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "mailto:") {
					href, linkStart = h, w.b.Len()
				}
			case paragraphElements[name]:
				w.breakLine(2)
				if name == "pre" {
					pre++
				}
			case lineElements[name]:
				w.breakLine(1)
				if name == "li" {
					w.item = false // an empty item before this one
					w.breakLine(1)
					w.write("- ")
					w.item = true
				}
			}
		case html.EndTagToken:
			raw, _ := z.TagName()
			name := string(raw)
			switch {
			case hidden != "":
				if name == hidden {
					hidden = ""
				}
			case name == "a":
				endLink()
			case paragraphElements[name]:
				w.breakLine(2)
				if name == "pre" && pre > 0 {
					pre--
				}
			case lineElements[name]:
				w.breakLine(1)
			}
		}
	}
}
