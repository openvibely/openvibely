package channel

import (
	"net/mail"
	"regexp"
	"strings"
)

func ValidAddress(s string) bool {
	a, err := mail.ParseAddress(s)
	return err == nil && a.Address == s && strings.ToLower(s) == s && !strings.ContainsAny(s, "\r\n\x00,;<> ")
}

var repoName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/[a-z0-9_.-]+$`)

func ValidRepository(host, target string) bool {
	h, name, ok := strings.Cut(target, "/")
	return ok && host != "" && h == host && repoName.MatchString(name) && !strings.HasSuffix(name, "/.") && !strings.HasSuffix(name, "/..")
}

func IsBot(provider string) bool {
	return provider == "telegram" || provider == "discord" || provider == "slack"
}
