package directory

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// PersonPrefix is how the subject of a person begins.
const PersonPrefix = "user:"

// The longest texts the directory keeps, in characters.
const (
	MaxName      = 200
	MaxEmail     = 254
	MaxGroupName = 100
)

// maxIDLen is the longest id the host takes.
const maxIDLen = 63

// ValidID reports whether id is one the host could hold: a DNS-1123 label of
// lowercase letters, digits and '-', starting and ending with a letter or a
// digit, at most 63 bytes. It is the host's own rule for every id.
func ValidID(id string) bool {
	if id == "" || len(id) > maxIDLen {
		return false
	}

	for i := range len(id) {
		c := id[i]

		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-' && i > 0 && i < len(id)-1:
		default:
			return false
		}
	}

	return true
}

// ValidSubject reports whether subject names a person the host could hold:
// user: and a valid id.
func ValidSubject(subject string) bool {
	id, person := strings.CutPrefix(subject, PersonPrefix)

	return person && ValidID(id)
}

// ValidText reports whether text is one the directory keeps: valid UTF-8, no
// control character, and at most limit characters.
func ValidText(text string, limit int) bool {
	if !utf8.ValidString(text) || utf8.RuneCountInString(text) > limit {
		return false
	}

	return !strings.ContainsFunc(text, unicode.IsControl)
}

// CleanText makes a text from outside one the directory keeps: it drops what
// is not valid UTF-8 and every control character, trims it, and cuts it to
// limit characters.
func CleanText(text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || unicode.IsControl(r) {
			return -1
		}

		return r
	}, text)

	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) <= limit {
		return text
	}

	return strings.TrimSpace(string([]rune(text)[:limit]))
}
