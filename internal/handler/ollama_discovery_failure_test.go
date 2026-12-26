package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service/providerdiscovery"
	"github.com/stretchr/testify/require"
)

func TestOllamaFailedDiscoveryPreservesContext(t *testing.T) {
	h, _, repo := setupTestHandler(t)
	var phase atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			w.Write([]byte(`{"models":[{"name":"muse-ember:latest"}]}`))
		case "/api/ps":
			switch phase.Load() {
			case 0:
				w.Write([]byte(`{"models":[{"name":"muse-ember:latest","context_length":65536}]}`))
			case 1:
				// Exercise a failed refresh without waiting through HTTP retry backoff.
				w.WriteHeader(http.StatusBadRequest)
			case 2:
				w.Write([]byte(`invalid`))
			default:
				w.Write([]byte(`{"models":[]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	h.providerCatalogFetch = (providerdiscovery.Client{HTTP: server.Client()}).Fetch
	ctx := context.Background()
	cfg := &models.LLMConfig{Name: "Local", Provider: models.ProviderOllama, Model: "muse-ember:latest", OllamaBaseURL: server.URL}
	connection, err := repo.CreateProviderConnection(ctx, cfg, "Local")
	require.NoError(t, err)
	for i := int32(0); i < 4; i++ {
		phase.Store(i)
		h.refreshProviderForAction(ctx, *connection)
		saved, err := repo.GetByID(ctx, cfg.ID)
		require.NoError(t, err)
		connection, err = repo.GetProviderConnection(ctx, connection.ID)
		require.NoError(t, err)
		if i == 3 {
			require.Zero(t, saved.ProviderContextWindow)
			require.Zero(t, connection.Catalog[0].ContextWindow)
		} else {
			require.Equal(t, 65536, saved.ProviderContextWindow)
			require.Equal(t, 65536, connection.Catalog[0].ContextWindow)
		}
		if i == 1 || i == 2 {
			require.NotEmpty(t, connection.LastError)
		} else {
			require.Empty(t, connection.LastError)
		}
	}
}
