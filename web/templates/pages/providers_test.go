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
