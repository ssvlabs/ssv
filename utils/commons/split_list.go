package commons

import "strings"

// SplitList returns the entries of a ";"-separated setting, without the spaces around them and without empty ones,
// such as the one a trailing ";" leaves.
func SplitList(list string) []string {
	var entries []string
	for entry := range strings.SplitSeq(list, ";") {
		if entry = strings.TrimSpace(entry); entry != "" {
			entries = append(entries, entry)
		}
	}
	return entries
}
