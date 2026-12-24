package trash

import (
	"encoding/base64"
	"strings"
	"unicode/utf16"
)

// folder is a folder of the server.
type folder struct {
	name  string // decoded
	delim rune   // 0 if the server has no hierarchy
}

// matches reports whether the folder can be the one with this path on disk,
// where the separator is always a slash. A program that synchronizes email may
// write names decoded, or in the modified UTF-7 of the protocol.
func (f folder) matches(local string) bool {
	if strings.EqualFold(f.name, "INBOX") {
		return strings.EqualFold(local, "INBOX")
	}
	parts := []string{f.name}
	if f.delim != 0 {
		parts = strings.Split(f.name, string(f.delim))
	}
	if strings.Join(parts, "/") == local {
		return true
	}
	for i, p := range parts {
		parts[i] = encodeUTF7(p)
	}
	return strings.Join(parts, "/") == local
}

var utf7 = base64.NewEncoding("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+,").WithPadding(base64.NoPadding)

// encodeUTF7 writes a name in the modified UTF-7 of RFC 3501.
func encodeUTF7(s string) string {
	var out strings.Builder
	var other []rune
	flush := func() {
		if len(other) == 0 {
			return
		}
		var b []byte
		for _, u := range utf16.Encode(other) {
			b = append(b, byte(u>>8), byte(u))
		}
		out.WriteString("&" + utf7.EncodeToString(b) + "-")
		other = nil
	}
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			other = append(other, r)
			continue
		}
		flush()
		if r == '&' {
			out.WriteString("&-")
		} else {
			out.WriteRune(r)
		}
	}
	flush()
	return out.String()
}
