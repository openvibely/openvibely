package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestChannelPermissionsHTTP(t *testing.T) {
	h, e, _, env := setupTestHandlerWithStores(t)
	p := createProject(t, h, "Channel permissions")
	other := createProject(t, h, "Other")
	ctx := models.WithPrincipal(context.Background(), models.Principal{UserID: models.BootstrapUserID, Role: "owner"})
	s := env.ChannelConnections
	require.NoError(t, s.Save(ctx, channel.Connection{ID: "one", Provider: "x", Scope: "app", Account: "42", CredentialRef: "private-ref", OwnerKind: "organization", OwnerID: "default", Enabled: true}, 0))
	require.NoError(t, s.Assign(ctx, p.ID, "one", true, false, 0))
	r := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.ConfigureConnections(s, nil, s.Authorize)
	h.SetChannelMessageRouter(r)
	call := func(project, body string, status int) channel.Snapshot {
		t.Helper()
		method := "POST"
		if body == "" {
			method = "GET"
		}
		req := httptest.NewRequest(method, "/channels/permissions?project_id="+project+"&provider=x", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		if err := h.channelPermissions(c); err != nil {
			e.HTTPErrorHandler(err, c)
		}
		require.Equal(t, status, rec.Code, rec.Body.String())
		require.NotContains(t, rec.Body.String(), "private-ref")
		if status != 200 {
			return channel.Snapshot{}
		}
		var result []channel.Snapshot
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		require.Len(t, result, 1)
		return result[0]
	}
	base := call(p.ID, "", 200)
	call(other.ID, "", 403)
	call(p.ID, `{"effective":"allow"}`, 400)
	body := fmt.Sprintf(`{"changes":[{"provider":"x","version":"%s","edits":[{"ids":["one"],"field":"inbound.sender","op":"replace","members":[]}]}]}`, base.Version)
	preview := call(p.ID, strings.Replace(body, "{", `{"preview":true,`, 1), 200)
	require.Equal(t, 1, preview.Filters["inbound.sender"].CustomList)
	require.Equal(t, base.Version, preview.Version)
	require.Equal(t, 0, call(p.ID, "", 200).Custom)
	saved := call(p.ID, body, 200)
	require.NotEqual(t, base.Version, saved.Version)
	require.Equal(t, 1, saved.ChangedAccounts)
	call(p.ID, body, 409)
}
