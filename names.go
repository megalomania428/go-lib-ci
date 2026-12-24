// Package ci is documented in doc.go.
package ci

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// validSegment rejects names that could change the path or be lost in transit.
func validSegment(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/") &&
		utf8.ValidString(name) && strings.IndexFunc(name, unicode.IsControl) < 0
}
