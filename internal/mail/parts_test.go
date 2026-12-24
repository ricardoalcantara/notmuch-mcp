package mail

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ricardoalcantara/notmuch-mcp/internal/nm"
)

func body(t *testing.T, js string) []nm.Part {
	t.Helper()
	var ps []nm.Part
	if err := json.Unmarshal([]byte(js), &ps); err != nil {
		t.Fatal(err)
	}
	return ps
}

func TestAnalyze(t *testing.T) {
	const (
		plain  = `{"content-type":"text/plain","content":"plain version"}`
		html   = `{"content-type":"text/html","content":"<p>html <b>version</b></p>"}`
		logo   = `{"content-type":"image/png","content-id":"logo@x","filename":"logo.png","content-disposition":"inline","content-length":77,"content-transfer-encoding":"base64"}`
		scan   = `{"content-type":"application/pdf","content-disposition":"inline","content-id":"<c@d>","filename":"scan.pdf"}`
		footer = `{"content-type":"text/plain","content":"list footer"}`
	)
	multi := func(kind string, parts ...string) string {
		return `{"content-type":"multipart/` + kind + `","content":[` + strings.Join(parts, ",") + `]}`
	}
	for name, tc := range map[string]struct {
		body, text string
		html       bool
		files      string
	}{
		"plain only":             {plain, "plain version", false, ""},
		"html only":              {html, "html version", true, ""},
		"alternative":            {multi("alternative", plain, html), "plain version", false, ""},
		"alternative, html last": {multi("alternative", html, plain), "plain version", false, ""},
		"alternative with an empty text": {multi("alternative", `{"content-type":"text/plain","content":" \n"}`, html),
			"html version", true, ""},
		"alternative with related":      {multi("alternative", plain, multi("related", html, logo)), "plain version", false, ""},
		"html body and a text footer":   {multi("mixed", html, footer), "html version\n\nlist footer", true, ""},
		"two texts":                     {multi("mixed", plain, footer), "plain version\n\nlist footer", false, ""},
		"html split by an image":        {multi("mixed", html, logo, html), "html version\n\nhtml version", true, ""},
		"image without html":            {multi("mixed", plain, logo), "plain version", false, "logo.png image/png 57"},
		"inline pdf with a content id":  {multi("related", html, scan), "html version", true, "scan.pdf application/pdf 0"},
		"attached text is not the body": {multi("mixed", plain, `{"content-type":"text/html","content":"<p>x","content-disposition":"attachment","filename":"evil.html","content-length":80}`), "plain version", false, "evil.html text/html 80"},
		"attachment only":               {multi("mixed", `{"content-type":"application/octet-stream","content-disposition":"attachment","filename":"data.bin","content-length":10}`), "", false, "data.bin application/octet-stream 10"},
		"forwarded message": {multi("mixed", plain, `{"content-type":"message/rfc822","content-disposition":"inline","content":[{"headers":{"Subject":"Inner"},"body":[`+plain+`]}]}`),
			"plain version", false, "message.eml message/rfc822 0"},
		"empty": {"", "", false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			v := Analyze(body(t, "["+tc.body+"]"), false)
			var files []string
			for _, a := range v.Attachments {
				size, _ := json.Marshal(a.Size)
				files = append(files, a.Name+" "+a.Type+" "+string(size))
			}
			if v.Text != tc.text || v.FromHTML != tc.html || strings.Join(files, ", ") != tc.files {
				t.Errorf("%+v", v)
			}
		})
	}
}

func TestHTMLVersion(t *testing.T) {
	const (
		stub  = `{"content-type":"text/plain","content":"Your mail client does not support HTML."}`
		html  = `{"content-type":"text/html","content":"<p>Total: 10</p>"}`
		blank = `{"content-type":"text/html","content":" "}`
		logo  = `{"content-type":"image/png","content-id":"logo@x","filename":"logo.png"}`
		note  = `{"content-type":"text/plain","content":"footer"}`
	)
	multi := func(kind string, parts ...string) string {
		return `{"content-type":"multipart/` + kind + `","content":[` + strings.Join(parts, ",") + `]}`
	}
	const plain = "Your mail client does not support HTML."
	for name, tc := range map[string]struct {
		body, text, asHTML string
		available          bool
	}{
		"both":                  {multi("alternative", stub, html), plain, "Total: 10", true},
		"html first":            {multi("alternative", html, stub), plain, "Total: 10", true},
		"html with images":      {multi("alternative", stub, multi("related", html, logo)), plain, "Total: 10", true},
		"inside mixed":          {multi("mixed", multi("alternative", stub, html), note), plain + "\n\nfooter", "Total: 10\n\nfooter", true},
		"nested alternatives":   {multi("alternative", stub, multi("mixed", multi("alternative", note, html))), plain, "Total: 10", true},
		"plain only":            {stub, plain, plain, false},
		"blank html":            {multi("alternative", stub, blank), plain, plain, false},
		"html already shown":    {multi("alternative", `{"content-type":"text/plain","content":""}`, html), "Total: 10", "Total: 10", false},
		"html is not a version": {multi("mixed", stub, html), plain + "\n\nTotal: 10", plain + "\n\nTotal: 10", false},
	} {
		t.Run(name, func(t *testing.T) {
			parts := body(t, "["+tc.body+"]")
			if v := Analyze(parts, false); v.Text != tc.text || v.HTMLAvailable != tc.available {
				t.Errorf("%+v", v)
			}
			if v := Analyze(parts, true); v.Text != tc.asHTML || v.HTMLAvailable || len(v.Attachments) != 0 {
				t.Errorf("as HTML: %+v", v)
			}
		})
	}
}

// Each level is parsed again, so a hostile message could take minutes.
func TestDeeplyNestedMultipart(t *testing.T) {
	js := `{"content-type":"text/plain","content":"` + strings.Repeat("x", 100<<10) + `"}`
	for range 1500 {
		js = `{"content-type":"multipart/mixed","content":[` + js + `]}`
	}
	parts := body(t, "["+js+"]")
	start := time.Now()
	v := Analyze(parts, false)
	if v.Text != "" || len(v.Attachments) != 1 || v.Attachments[0].Type != "multipart/mixed" {
		t.Errorf("%d bytes of text, %+v", len(v.Text), v.Attachments)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

func TestDecodedSize(t *testing.T) {
	// One megabyte in base64 with line breaks takes 1,416,502 bytes.
	if got := DecodedSize(nm.Part{Length: 1416502, Encoding: "base64"}); got < 1040000 || got > 1057000 {
		t.Errorf("DecodedSize = %d, want about 1048576", got)
	}
	if got := DecodedSize(nm.Part{Length: 1000, Encoding: "7bit"}); got != 1000 {
		t.Errorf("7bit size = %d", got)
	}
}
