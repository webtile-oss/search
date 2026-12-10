package vertical

import "testing"

func TestTruncateBytesUTF8SmallBounds(t *testing.T) {
	t.Parallel()
	if got := truncateBytesUTF8("abcdef", 2); len(got) > 2 || got != "ab" {
		t.Fatalf("truncateBytesUTF8(%q, 2) = %q (len=%d), want %q", "abcdef", got, len(got), "ab")
	}
	if got := truncateBytesUTF8("αβγ", 1); len(got) > 1 || got != "" {
		t.Fatalf("truncateBytesUTF8(%q, 1) = %q (len=%d), want %q", "αβγ", got, len(got), "")
	}
	if got := truncateBytesUTF8("αβγ", 2); len(got) > 2 || got != "α" {
		t.Fatalf("truncateBytesUTF8(%q, 2) = %q (len=%d), want %q", "αβγ", got, len(got), "α")
	}
}
