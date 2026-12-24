// Package mail turns notmuch's MIME part tree into what an agent reads: the
// text of a message and the list of its attachments.
package mail

import (
	"slices"
	"strings"

	"github.com/ricardoalcantara/notmuch-mcp/internal/nm"
)

// View is what a message shows.
type View struct {
	Text          string // uncleaned
	FromHTML      bool   // Text, or some of it, was converted from HTML
	HTMLAvailable bool   // the message has an HTML version that is not in Text
	Attachments   []Attachment
}

// Attachment is one part that is not in the text.
type Attachment struct {
	Name string // as given by the sender
	Type string
	Size int64 // estimated decoded size
}

// maxDepth bounds nested multiparts, whose content is parsed once per level.
const maxDepth = 30

type segment struct {
	text string
	html bool
}

type walker struct {
	preferHTML  bool
	skippedHTML bool // an HTML version was left out
	attachments []Attachment
	inline      []Attachment // with a Content-ID, sorted out in Analyze
	html        bool         // the message has an HTML body
}

// Analyze walks a message body. Every part shown inline is in the text, in
// order, except that only one version of a multipart/alternative is: the plain
// text, unless it is empty or the caller prefers HTML.
func Analyze(body []nm.Part, preferHTML bool) View {
	w := walker{preferHTML: preferHTML}
	var segments []segment
	for _, p := range body {
		segments = append(segments, w.walk(p, 0)...)
	}
	var v View
	var texts []string
	for _, s := range segments {
		text := s.text
		if s.html {
			text = HTMLToText(text)
		}
		if strings.TrimSpace(text) != "" {
			texts = append(texts, text)
			v.FromHTML = v.FromHTML || s.html
		}
	}
	v.Text = strings.Join(texts, "\n\n")
	v.HTMLAvailable = w.skippedHTML
	v.Attachments = w.attachments
	// Inline parts with a Content-ID are hidden only when they are images
	// that the HTML body can show.
	for _, a := range w.inline {
		if !w.html || !strings.HasPrefix(a.Type, "image/") {
			v.Attachments = append(v.Attachments, a)
		}
	}
	return v
}

func isPlainText(s []segment) bool {
	blank := true
	for _, s := range s {
		if s.html {
			return false
		}
		blank = blank && strings.TrimSpace(s.text) == ""
	}
	return !blank
}

func hasHTML(s []segment) bool {
	return slices.ContainsFunc(s, func(s segment) bool { return s.html && strings.TrimSpace(s.text) != "" })
}

func (w *walker) walk(p nm.Part, depth int) []segment {
	ct := strings.ToLower(strings.TrimSpace(p.ContentType))
	a := Attachment{Name: p.Filename, Type: ct, Size: DecodedSize(p)}
	switch {
	case strings.HasPrefix(ct, "multipart/") && depth < maxDepth:
		var versions [][]segment
		for _, k := range p.Children() {
			if s := w.walk(k, depth+1); len(s) > 0 {
				versions = append(versions, s)
			}
		}
		if ct != "multipart/alternative" || len(versions) == 0 {
			return slices.Concat(versions...)
		}
		html := slices.IndexFunc(versions, hasHTML)
		if w.preferHTML && html >= 0 {
			return versions[html]
		}
		if i := slices.IndexFunc(versions, isPlainText); i >= 0 {
			w.skippedHTML = w.skippedHTML || html >= 0
			return versions[i]
		}
		return versions[len(versions)-1]
	case ct == "message/rfc822" && a.Name == "":
		a.Name = "message.eml"
	case !strings.EqualFold(strings.TrimSpace(p.Disposition), "attachment"):
		if s, ok := p.Text(); ok && (ct == "text/plain" || ct == "text/html") {
			w.html = w.html || ct == "text/html"
			return []segment{{s, ct == "text/html"}}
		}
		if p.ContentID != "" && !strings.HasPrefix(ct, "text/") {
			w.inline = append(w.inline, a)
			return nil
		}
	}
	w.attachments = append(w.attachments, a)
	return nil
}

// DecodedSize estimates the decoded size from notmuch's content-length, which
// is the encoded size. Base64 bodies use 76-character lines plus a newline,
// so decoded ≈ encoded × 76/77 × 3/4 = encoded × 57/77.
func DecodedSize(p nm.Part) int64 {
	if strings.EqualFold(p.Encoding, "base64") {
		return p.Length * 57 / 77
	}
	return p.Length
}
