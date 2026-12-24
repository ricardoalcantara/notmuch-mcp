package mail

import (
	"strings"
	"unicode"
)

// Misleading tells characters that make a text look different from what it
// contains: the ones that reorder it on the screen, and invisible copies of
// ASCII. Marks that languages written from right to left need are not here.
func Misleading(r rune) bool {
	return r >= '\u202A' && r <= '\u202E' || r >= '\u2066' && r <= '\u2069' || r >= 0xE0000 && r <= 0xE007F
}

// Clean makes text written by a stranger safe to pass on: valid UTF-8, Unix
// line breaks, and none of the characters that act on a terminal, reorder the
// text on the screen or hide text in it.
func Clean(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n', r == '\t':
			return r
		case r == '\u2028', r == '\u2029':
			return '\n'
		case unicode.IsControl(r), Misleading(r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
}

// CleanLine is Clean for a value that must stay on one line.
func CleanLine(s string) string { return strings.Join(strings.Fields(Clean(s)), " ") }
