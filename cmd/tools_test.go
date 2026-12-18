package main

import (
	"testing"
	"unicode/utf8"
)

func TestTruncateRunes(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		max     int
		want    string
		wantCut bool
	}{
		{"under the limit", "hello", 10, "hello", false},
		{"exact limit", "hello", 5, "hello", false},
		{"over the limit", "hello world", 5, "hello", true},
		{"multi-byte runes are not split", "äää", 2, "ää", true},
		{"negative max clamps to zero", "abc", -5, "", true},
		{"zero max", "abc", 0, "", true},
		{"empty input", "", 5, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, cut := truncateRunes(tc.in, tc.max)
			if got != tc.want || cut != tc.wantCut {
				t.Errorf("truncateRunes(%q, %d) = %q, %v; want %q, %v", tc.in, tc.max, got, cut, tc.want, tc.wantCut)
			}
			if !utf8.ValidString(got) {
				t.Errorf("result is not valid UTF-8: %q", got)
			}
		})
	}
}
