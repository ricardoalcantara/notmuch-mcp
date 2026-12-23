package mail

import (
	"strings"
	"testing"
	"time"
)

func TestHTMLToText(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"white space":    {"<p>one\n   two<b> three</b>four&nbsp; five </p>\n", "one two threefour five"},
		"blocks":         {"<h1>Title</h1><p>a</p><div>b</div><div>c<br>d</div>", "Title\n\na\n\nb\nc\nd"},
		"empty blocks":   {"<div><div><p></p></div></div><p>a</p><p> </p><p>b</p>", "a\n\nb"},
		"list":           {"<ul><li>one</li><li><p>two</p></li><li></li><li>x</ul>y", "- one\n- two\n\n- \n- x\n\ny"},
		"table":          {"<table><tr><td>a</td><td>b</td></tr><tr><td>c</td></tr></table>", "a b\nc"},
		"entities":       {"caf&eacute; &lt;b&gt; &amp;amp; &#8364;", "café <b> &amp; €"},
		"pre":            {"<pre>a\n  b</pre>c", "a\n  b\n\nc"},
		"hidden":         {"<title>t</title><style>p{}</style><script>alert('<p>x</p>')</script><!-- c -->a", "a"},
		"noscript":       {"<noscript><p>a</p><img alt=b></noscript>", "a\n\n[b]"},
		"link":           {`See <a href="https://example.com/x">this page</a>, please`, "See this page (https://example.com/x), please"},
		"plain link":     {`<a href="https://example.com/">https://example.com/</a>`, "https://example.com/"},
		"deceptive link": {`<a href="https://evil.example.com/">https://example.com/</a>`, "https://example.com/ (https://evil.example.com/)"},
		"mail link":      {`<a href="mailto:a@example.com">a@example.com</a>`, "a@example.com"},
		"image link":     {`a <a href="https://example.com/"><img src="https://example.com/i.png"></a> b`, "a (https://example.com/) b"},
		"block link":     {`<a href="https://example.com/"><div>a</div></a><p>b</p>`, "a (https://example.com/)\n\nb"},
		"script link":    {`<a href="javascript:x()">a</a>`, "a"},
		"unclosed link":  {`<a href="https://example.com/1">a<a href="https://example.com/2">b`, "a (https://example.com/1)b (https://example.com/2)"},
		"not closed":     {"<p>a<div>b<table><tr><td>c", "a\nb\n\nc"},
		"not html":       {"a < b", "a < b"},
		"empty":          {"", ""},
	} {
		if got := HTMLToText(tc.in); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, tc.want)
		}
	}
}

// Four times the HTML must take about four times as long, not sixteen.
func TestHTMLToTextIsLinear(t *testing.T) {
	measure := func(size int) time.Duration {
		start := time.Now()
		for _, unit := range []string{"<div>", "<a href=https://example.com/>x", "<table><tr><td>", "<", "<!--", "&", "<p", "<pre>", "<li>", "<script>"} {
			HTMLToText(strings.Repeat(unit, size/len(unit)))
		}
		return time.Since(start)
	}
	small, large := measure(256<<10), measure(1<<20)
	if large > 10*small {
		t.Errorf("%v, and %v for four times as much", small, large)
	}
}

func TestClean(t *testing.T) {
	in := "a\r\nb\rc\td\x00\x1b[31m\u0085\u202Efdp\u2066x\u2069\U000E0068\U000E0069 é 👩‍💻\xff"
	if got, want := Clean(in), "a\nb\nc\td[31mfdpx é 👩‍💻\uFFFD"; got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if got := CleanLine(" a\r\n b\u2028c\t\td "); got != "a b c d" {
		t.Errorf("got %q", got)
	}
}
