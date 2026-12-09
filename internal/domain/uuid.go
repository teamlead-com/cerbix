package domain

// IsUUID is the one definition of a UUID in a request (iter-0232 round 3, D-0297): 32 hexadecimal
// digits, either case, in the hyphenated 8-4-4-4-12 form — what openapi.yaml's `format: uuid`
// names and how every id this server issues is spelled. It does not check the variant or version
// bits. PostgreSQL's uuid input takes more (no hyphens, a hyphen after any group of four, braces);
// those spellings are not ids to the API, on any route, so the same entity is never named twice.
func IsUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}
