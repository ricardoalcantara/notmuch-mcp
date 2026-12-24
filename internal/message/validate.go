package message

import (
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ricardoalcantara/notmuch-mcp/internal/mail"
)

const (
	maxSubjectRunes  = 500
	maxFilenameBytes = 255
)

// addressPattern is deliberately narrower than RFC 5321: ASCII only, no quoted
// local part and no address literal. Everything it accepts is safe to place in
// a header and in an SMTP command as is.
var addressPattern = regexp.MustCompile(
	"^[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+(\\.[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+)*" +
		"@[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$")

// ValidateAddress accepts a bare address such as user@example.com.
func ValidateAddress(s string) error {
	if len(s) > 254 || strings.IndexByte(s, '@') > 64 || !addressPattern.MatchString(s) {
		return errors.New("must be a plain ASCII address such as user@example.com, without a display name")
	}
	return nil
}

// flags are the only emoji with invisible copies of ASCII: England, Scotland
// and Wales. Any other use of those characters hides text.
var flags = strings.NewReplacer(
	"\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F", "",
	"\U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F", "",
	"\U0001F3F4\U000E0067\U000E0062\U000E0077\U000E006C\U000E0073\U000E007F", "")

// checkHonest rejects characters that would make the preview look different
// from what is sent.
func checkHonest(s string) error {
	if strings.ContainsFunc(flags.Replace(s), mail.Misleading) {
		return errors.New("must not contain text direction overrides or invisible characters")
	}
	return nil
}

// ValidateHeaderText rejects anything that could end a header line or make the
// text display differently from what it contains.
func ValidateHeaderText(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("is not valid UTF-8")
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return errors.New("must not contain line breaks or control characters")
		}
	}
	return checkHonest(s)
}

func validateBody(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("is not valid UTF-8")
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return errors.New("must not contain control characters")
		}
	}
	return checkHonest(s)
}

func validateFilename(s string) error {
	if s == "" {
		return errors.New("is required")
	}
	if len(s) > maxFilenameBytes {
		return errors.New("is too long")
	}
	if strings.ContainsAny(s, `/\`) || s == "." || s == ".." {
		return errors.New("must be a file name, not a path")
	}
	// Some mail clients decode this in a file name and show another name.
	if strings.Contains(s, "=?") {
		return errors.New(`must not contain "=?"`)
	}
	return ValidateHeaderText(s)
}
