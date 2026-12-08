package pages

import (
	"bytes"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/html"
)

func TestProviderCardHeadingsShowDistinctAccountNames(t *testing.T) {
	connections := []models.ProviderConnection{
		{ID: "personal", Name: "Personal <account>", Provider: models.ProviderOpenAI},
		{ID: "work", Name: "Work & team", Provider: models.ProviderOpenAI},
	}
	var out bytes.Buffer
	require.NoError(t, ProvidersContent(connections).Render(t.Context(), &out))
	root, err := html.Parse(strings.NewReader(out.String()))
	require.NoError(t, err)
	var headings []string
	var text func(*html.Node) string
	text = func(n *html.Node) string {
		if n.Type == html.TextNode {
			return n.Data
		}
		var result string
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			result += text(child)
		}
		return result
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "h3" {
			headings = append(headings, strings.TrimSpace(text(n)))
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	require.Contains(t, headings, connections[0].Name)
	require.Contains(t, headings, connections[1].Name)
}

func TestProviderAccountIdentityBadges(t *testing.T) {
	connections := []models.ProviderConnection{
		{ID: "personal", Name: "OpenAI", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, AccountIdentity: "personal@example.com"},
		{ID: "work", Name: "OpenAI", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, AccountIdentity: "Work <account> & team"},
		{ID: "guest", Name: "Guest", Guest: true, AccountIdentity: "should-not-appear@example.com"},
		{ID: "unknown", Name: "Unknown"},
	}
	var out bytes.Buffer
	require.NoError(t, ProvidersContent(connections).Render(t.Context(), &out))
	rendered := out.String()
	root, err := html.Parse(strings.NewReader(rendered))
	require.NoError(t, err)
	var badgeCount int
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			for _, attr := range n.Attr {
				if attr.Key == "data-provider-account-identity" {
					badgeCount++
					break
				}
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	require.Equal(t, 2, badgeCount)
	require.Contains(t, rendered, "personal@example.com")
	require.Contains(t, rendered, "Work &lt;account&gt; &amp; team")
	require.NotContains(t, rendered, "should-not-appear@example.com")
	require.NotContains(t, rendered, "Work <account> & team")
}

func TestProviderCardReauthenticationOverridesCachedCatalog(t *testing.T) {
	for _, lastError := range []string{"", "Previous discovery failure"} {
		var out bytes.Buffer
		require.NoError(t, ProvidersContent([]models.ProviderConnection{{ID: "ov", Name: "OV", AuthMethod: models.AuthMethodOAuth, NeedsReauth: true, CatalogSource: "live", LastError: lastError}}).Render(t.Context(), &out))
		require.Contains(t, out.String(), ">Reconnect required</span>")
		require.NotContains(t, out.String(), `class="badge badge-success badge-sm">Connected</span>`)
	}
}
