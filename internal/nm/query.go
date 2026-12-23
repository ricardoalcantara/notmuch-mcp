package nm

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxQueryLen bounds user queries passed to notmuch.
const MaxQueryLen = 1000

// maxMsgIDLen is the RFC 5322 line limit; real message ids are far shorter.
const maxMsgIDLen = 998

// ErrBadQuery is returned for a query that notmuch cannot run. The text of the
// error is for whoever wrote the query, and may repeat parts of it.
var ErrBadQuery = errors.New("invalid search")

// Args builds a notmuch argument list. The query always comes last, as one
// argument, after "--", so it can never be read as an option.
func Args(sub string, opts []string, query string) []string {
	args := make([]string, 0, len(opts)+3)
	args = append(args, sub)
	args = append(args, opts...)
	return append(args, "--", query)
}

// ValidThreadID reports whether s looks like a notmuch thread id (16 lowercase hex digits).
func ValidThreadID(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// ValidMsgID reports whether s can be a message id: valid UTF-8, no control
// characters, 1..998 bytes.
func ValidMsgID(s string) bool {
	if len(s) == 0 || len(s) > maxMsgIDLen || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// EncodeMsgID makes an opaque cursor of a message id.
func EncodeMsgID(id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(id))
}

// DecodeMsgID reverses EncodeMsgID and validates the result.
func DecodeMsgID(s string) (string, bool) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || !ValidMsgID(string(b)) {
		return "", false
	}
	return string(b), true
}

// QuoteTerm returns prefix:"v" with embedded double quotes doubled, which is
// how the notmuch/Xapian query parser escapes them inside a phrase.
func QuoteTerm(prefix, v string) string {
	return prefix + `:"` + strings.ReplaceAll(v, `"`, `""`) + `"`
}

// NormalizeQuery trims q, maps an empty query to "*", and rejects queries that
// are too long, contain line breaks, or could not be combined with another
// term: an open quote or parenthesis would swallow the date limit of the next
// page.
func NormalizeQuery(q string) (string, error) {
	q = strings.TrimSpace(q)
	if len(q) > MaxQueryLen {
		return "", fmt.Errorf("%w: it must have at most %d bytes", ErrBadQuery, MaxQueryLen)
	}
	if strings.ContainsAny(q, "\r\n\x00") {
		return "", fmt.Errorf("%w: it must be a single line", ErrBadQuery)
	}
	if q == "" {
		return "*", nil
	}
	quoted, depth := false, 0
	for i := 0; i < len(q) && depth >= 0; i++ {
		switch {
		case q[i] == '"':
			quoted = !quoted
		case quoted:
		case q[i] == '(':
			depth++
		case q[i] == ')':
			depth--
		}
	}
	if quoted {
		return "", fmt.Errorf("%w: a double quote is not closed", ErrBadQuery)
	}
	if depth != 0 {
		return "", fmt.Errorf("%w: the parentheses are not balanced; put a term that contains one between double quotes", ErrBadQuery)
	}
	return q, nil
}
