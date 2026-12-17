package viber

import "testing"

func TestRecipient(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"+960 995-4614", "9609954614"},
		{"(555) 010-9999", "5550109999"},
		{"abcdefgh123=", "abcdefgh123="},     // 12-char MID passes through
		{"pa:publicacct1", "pa:publicacct1"}, // public account prefix
		{"Shanna", "Shanna"},                 // a name: the daemon resolves it
		{"  9607988692  ", "9607988692"},
	}
	for _, c := range cases {
		if got := Recipient(c.in); got != c.want {
			t.Errorf("Recipient(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestLooksLikeAddress(t *testing.T) {
	yes := []string{"+960 9954614", "abcdefgh123=", "pa:xyz", "External:abc", "5550109999"}
	no := []string{"Shanna", "", "the weekend crew", "work friends"}
	for _, s := range yes {
		if !LooksLikeAddress(s) {
			t.Errorf("LooksLikeAddress(%q) = false, want true", s)
		}
	}
	for _, s := range no {
		if LooksLikeAddress(s) {
			t.Errorf("LooksLikeAddress(%q) = true, want false", s)
		}
	}
}
