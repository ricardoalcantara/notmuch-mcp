package mail

import (
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxFilenameBytes = 150

// SanitizeFilename makes a sender-supplied attachment name safe to show: no directory parts, no control or format characters (including
// bidi overrides), no quotes, backslashes or semicolons, no leading/trailing
// dots or spaces, at most 150 bytes (keeping the extension). Returns fallback
// when nothing usable is left.
func SanitizeFilename(name, fallback string) string {
	name = strings.ReplaceAll(name, `\`, "/")
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	for _, r := range name {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '"' || r == ';' {
			continue
		}
		b.WriteRune(r)
	}
	name = strings.Trim(b.String(), " .\t")
	if name == "" {
		return fallback
	}
	if len(name) > maxFilenameBytes {
		ext := path.Ext(name)
		if len(ext) > 20 {
			ext = ""
		}
		stem := name[:len(name)-len(ext)]
		limit := maxFilenameBytes - len(ext)
		for len(stem) > limit {
			_, size := utf8.DecodeLastRuneInString(stem)
			stem = stem[:len(stem)-size]
		}
		name = stem + ext
	}
	return name
}
