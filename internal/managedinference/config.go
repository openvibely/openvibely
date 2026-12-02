// Package managedinference contains OV's built-in hosted model connection.
package managedinference

import (
	"net/url"
	"os"
	"strings"
)

const Origin = "https://openvibely.ai"

// Workspace credentials stay in the server process and are never saved in model forms.
func WorkspaceCredential() (string, string) {
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("OPENVIBELY_HOSTED_SSO_ENABLED")), "true") {
		return "", ""
	}
	origin := strings.TrimRight(os.Getenv("OPENVIBELY_HOSTED_CONTROL_URL"), "/")
	token := os.Getenv("OPENVIBELY_HOSTED_AGENT_TOKEN")
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || token == "" {
		return "", ""
	}
	return origin, token
}
