package rolename

// Kebab converts a theme role name by lowercasing ASCII capitals and inserting
// a hyphen before each capital except at the start. Other runes are unchanged.
func Kebab(s string) string {
	out := make([]rune, 0, len(s)+4)
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				out = append(out, '-')
			}
			out = append(out, r+'a'-'A')
		} else {
			out = append(out, r)
		}
	}
	return string(out)
}
