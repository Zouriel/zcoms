package viber

import "strings"

// Recipient normalizes a Viber recipient into an RCS address. Viber addresses
// are MIDs — base64-ish ids 12 chars long, typically ending in '=' (the
// desktop store filters MIDs by exactly that shape, excluding "pa:" public
// accounts and "External:" prefixed contacts). Phone numbers are valid send
// targets too — the gateway resolves number → MID at send time — so a bare
// number is reduced to digits. A value that is neither (a contact or group
// name) passes through: the daemon resolves names before sending.
func Recipient(to string) string {
	to = strings.TrimSpace(to)
	if looksLikeMID(to) || strings.HasPrefix(to, "pa:") || strings.HasPrefix(to, "External:") {
		return to
	}
	var b strings.Builder
	for _, r := range to {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return to
	}
	return b.String()
}

// LooksLikeAddress reports whether s is already a Viber address (a phone
// number or a MID) rather than a contact or group name to look up.
func LooksLikeAddress(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if looksLikeMID(s) || strings.HasPrefix(s, "pa:") || strings.HasPrefix(s, "External:") {
		return true
	}
	for _, r := range s {
		if (r < '0' || r > '9') && r != '+' && r != ' ' && r != '-' && r != '(' && r != ')' {
			return false
		}
	}
	return true
}

// looksLikeMID reports whether s has the shape of a Viber MID: 12 characters
// of the base64 alphabet, typically '=' padded (the desktop's own SQL filter
// is length-12 plus base64-ish characters).
func looksLikeMID(s string) bool {
	if len(s) != 12 {
		return false
	}
	for i := 0; i < len(s); i++ {
		r := s[i]
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '+' || r == '/' || r == '=' {
			continue
		}
		return false
	}
	return true
}
