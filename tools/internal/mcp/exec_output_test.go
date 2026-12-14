package mcp

import "testing"

func TestNormalizeCommandOutput(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"crlf and terminal blanks", "one  \r\n\r\n\r\n two\t\r\n\r\n", "one\n\n two"},
		{"leading blanks", " \t\n\nvalue", "value"},
		{"preserve indentation and internal spaces", "  key: a  b\n    child", "  key: a  b\n    child"},
		{"unicode", "  café 世界  \r\n", "  café 世界"},
		{"empty", "\r\n \r\n", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeCommandOutput(tc.in); got != tc.want {
				t.Fatalf("normalizeCommandOutput(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
