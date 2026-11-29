package sourcecheck

import (
	"os"
	"regexp"
	"sort"
	"strings"
)

// Redact is redact.redact: the value of every environment variable whose name ends in _KEY, _TOKEN, _SECRET or
// _PASSWORD (8 characters or more), and any token= or key= query value, replaced by a placeholder. Every error
// string the package stores passes through it.
func Redact(message string) string {
	seen := map[string]bool{}
	var secrets []string
	for _, kvs := range os.Environ() {
		name, value, _ := strings.Cut(kvs, "=")
		up := strings.ToUpper(name)
		if (strings.HasSuffix(up, "_KEY") || strings.HasSuffix(up, "_TOKEN") || strings.HasSuffix(up, "_SECRET") ||
			strings.HasSuffix(up, "_PASSWORD")) && runeLen(value) >= 8 && !seen[value] {
			seen[value] = true
			secrets = append(secrets, value)
		}
	}
	sort.SliceStable(secrets, func(i, j int) bool { return runeLen(secrets[i]) > runeLen(secrets[j]) })
	s := message
	for _, sec := range secrets {
		s = strings.ReplaceAll(s, sec, "<redacted>")
	}
	return redactQueryRe.ReplaceAllString(s, "${1}<redacted>")
}

var redactQueryRe = regexp.MustCompile(`(?i)((?:token|key|api_key|apikey|secret)=)[^&` + pySpaceCls + `'"]+`)
