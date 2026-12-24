// Package ci is documented in doc.go.
package ci

import "testing"

func Test_validSegment(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"", false}, {".", false}, {"..", false}, {"/", false}, {"a/b", false},
		{"a\x00b", false}, {"\t", false}, {"\n", false}, {"\r", false}, {"\x1f", false},
		{"a\x7f", false}, {"\u0080", false}, {"\u009f", false}, {"\xff", false},
		{"...", true}, {".a", true}, {"a.", true}, {"a b", true}, {"é", true},
		{"\ufffd", true}, {"a\\b", true}, {"#?%", true}, {"\u00a0", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validSegment(tt.name); got != tt.want {
				t.Errorf("validSegment(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}
