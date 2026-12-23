package nm

import (
	"errors"
	"strings"
	"testing"
)

func TestArgsQueryAfterDashDash(t *testing.T) {
	for _, q := range []string{"-foo", "--format=raw", `a"b`, "ação ✓", "x\ny", "--"} {
		args := Args("search", []string{"--format=json", "--limit=51"}, q)
		n := len(args)
		if args[0] != "search" {
			t.Fatalf("subcommand = %q", args[0])
		}
		if args[n-1] != q || args[n-2] != "--" {
			t.Errorf("query %q: args tail = %q", q, args[n-2:])
		}
		for _, a := range args[1 : n-2] {
			if a == q {
				t.Errorf("query %q leaked into options: %q", q, args)
			}
		}
	}
}

func TestValidThreadID(t *testing.T) {
	if !ValidThreadID("000000000000006d") {
		t.Error("good id rejected")
	}
	for _, bad := range []string{"../x", "6d", "000000000000006D", "000000000000006dx", "", "000000000000006 "} {
		if ValidThreadID(bad) {
			t.Errorf("bad id %q accepted", bad)
		}
	}
}

func TestMsgIDRoundTrip(t *testing.T) {
	for _, id := range []string{
		"AB1CD234EF5678901234567890ABCDEF@mail.example.com",
		`weird"id with space@x`,
		"ação@example.com",
	} {
		enc := EncodeMsgID(id)
		if strings.ContainsAny(enc, "/+=?#%") {
			t.Errorf("encoded id %q is not URL-path safe", enc)
		}
		got, ok := DecodeMsgID(enc)
		if !ok || got != id {
			t.Errorf("round trip %q -> %q -> %q, %v", id, enc, got, ok)
		}
	}
}

func TestDecodeMsgIDRejectsBadInput(t *testing.T) {
	for _, id := range []string{"a\nb", "a\rb", "a\x00b", "", strings.Repeat("a", 999), "a\x7fb"} {
		if _, ok := DecodeMsgID(EncodeMsgID(id)); ok {
			t.Errorf("DecodeMsgID accepted %q", id)
		}
	}
	if _, ok := DecodeMsgID("!!!not-base64"); ok {
		t.Error("DecodeMsgID accepted invalid base64")
	}
}

func TestQuoteTerm(t *testing.T) {
	if got := QuoteTerm("folder", `a"b`); got != `folder:"a""b"` {
		t.Errorf("QuoteTerm = %s", got)
	}
	if got := QuoteTerm("id", "x@y"); got != `id:"x@y"` {
		t.Errorf("QuoteTerm = %s", got)
	}
}

func TestNormalizeQuery(t *testing.T) {
	cases := map[string]string{"": "*", "   ": "*", " from:x ": "from:x", "-foo": "-foo"}
	for in, want := range cases {
		got, err := NormalizeQuery(in)
		if err != nil || got != want {
			t.Errorf("NormalizeQuery(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := NormalizeQuery(strings.Repeat("a", 1001)); err == nil {
		t.Error("over-long query accepted")
	}
	if _, err := NormalizeQuery("a\nb"); err == nil {
		t.Error("query with newline accepted")
	}
}

// An open quote or parenthesis works in a query on its own, but would swallow
// the date limit that the next page adds.
func TestNormalizeQueryBalance(t *testing.T) {
	for _, q := range []string{`subject:"a (b"`, "(from:x or to:y) tag:z", `id:"a""b@x"`, `subject:"/\(a/"`} {
		if _, err := NormalizeQuery(q); err != nil {
			t.Errorf("%q: %v", q, err)
		}
	}
	for _, q := range []string{`"`, `"a`, "subject:(", "a) or (b", ")(", `"a"" b`} {
		if _, err := NormalizeQuery(q); !errors.Is(err, ErrBadQuery) {
			t.Errorf("%q: %v", q, err)
		}
	}
}
