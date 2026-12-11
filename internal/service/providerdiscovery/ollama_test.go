package providerdiscovery

import (
	"context"
	"net/http"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestOllamaCatalogAllocatedWindows(t *testing.T) {
	for _, tc := range []struct{ name, active string }{
		{"loaded", `{"models":[{"name":"muse-ember:latest","context_length":65536},{"model":"other:small","context_length":16384},{"name":"unrelated","context_length":999999}]}`},
		{"unloaded", `{"models":[]}`},
		{"invalid", `invalid`},
		{"nonpositive", `{"models":[{"name":"muse-ember","context_length":-1}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, "Bearer key", r.Header.Get("Authorization"))
				require.Equal(t, http.MethodGet, r.Method)
				switch r.URL.Path {
				case "/api/tags":
					return response(`{"models":[{"name":"muse-ember"},{"model":"other:small"},{"name":"unloaded:latest"}]}`), nil
				case "/api/ps":
					return response(tc.active), nil
				default:
					t.Fatalf("unexpected endpoint %s", r.URL.Path)
					return nil, nil
				}
			})}}
			catalog, err := c.Fetch(context.Background(), models.LLMConfig{Provider: models.ProviderOllama, OllamaBaseURL: "http://local/v1/", APIKey: "key"})
			if tc.name == "invalid" {
				require.Error(t, err)
				require.Nil(t, catalog)
				return
			}
			require.NoError(t, err)
			windows := map[string]int{}
			for _, m := range catalog {
				windows[m.ID] = m.ContextWindow
			}
			want := map[string]int{"muse-ember": 0, "other:small": 0, "unloaded:latest": 0}
			if tc.name == "loaded" {
				want["muse-ember"] = 65536
				want["other:small"] = 16384
			}
			require.Equal(t, want, windows)
		})
	}
}
