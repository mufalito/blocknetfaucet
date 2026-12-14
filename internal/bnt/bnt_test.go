package bnt

import "testing"

func TestParseAtomicAndFormat(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
		fmt  string
	}{
		{"0.5", 50_000_000, true, "0.5"},
		{"1", 100_000_000, true, "1"},
		{"0.02", 2_000_000, true, "0.02"},
		{" 12.34567899 ", 1_234_567_899, true, "12.34567899"},
		{"0.000000019", 1, true, "0.00000001"}, // >8 decimals truncated toward zero
		{"0", 0, false, ""},
		{"0.00000000", 0, false, ""},
		{"-1", 0, false, ""},
		{"abc", 0, false, ""},
		{"1.2.3", 0, false, ""},
		{"", 0, false, ""},
	}
	for _, tc := range cases {
		got, ok := ParseAtomic(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ParseAtomic(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
		if ok {
			if f := Format(got); f != tc.fmt {
				t.Errorf("Format(%d) = %q, want %q", got, f, tc.fmt)
			}
		}
	}
	if got := Format(0); got != "0" {
		t.Errorf("Format(0) = %q, want 0", got)
	}
}

func TestTruncate(t *testing.T) {
	addr := "BNT12345678901234567890abcdef"
	if got := TruncateMiddle(addr); got != "BNT12345678901…abcdef" {
		t.Errorf("TruncateMiddle = %q", got)
	}
	if got := TruncateTxid("0123456789abcdef"); got != "0123456789ab…" {
		t.Errorf("TruncateTxid = %q", got)
	}
	if got := TruncateTxid("short"); got != "short" {
		t.Errorf("TruncateTxid short = %q", got)
	}
}
