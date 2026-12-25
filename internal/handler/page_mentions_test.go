package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestPluginPageMentionDelivery(t *testing.T) {
	env := setupPluginPages(t)
	p := env.projA.ID
	org := service.NewOrganizationService(env.stores.Organizations, "secret")
	token, err := org.Invite(t.Context(), models.BootstrapUserID, "member")
	require.NoError(t, err)
	member, err := org.Accept(t.Context(), token, "recipient", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, env.stores.ProjectAccess.SetMember(t.Context(), models.BootstrapUserID, p, member.UserID, "viewer"))
	viewer := models.WithPrincipal(t.Context(), member.Principal)
	sender := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, Username: "alice", OrgID: models.DefaultOrgID})
	page := env.do(t, "GET", "/p/"+env.inA.ID+"?project_id="+p+"&chat=open", "", map[string]string{"HX-Request": "true"})
	require.Contains(t, page.Body.String(), "data-open-page-chat")
	require.Contains(t, page.Body.String(), `data-mention-people="true"`)
	ref := "[recipient](ov://user/" + member.UserID + ")"
	send := func() int {
		req := httptest.NewRequest(http.MethodPost, pluginAPI(env.inA.ID, p, "/chat"), strings.NewReader(url.Values{"message": {ref + " " + ref}}.Encode())).WithContext(sender)
		req.Header.Set("HX-Request", "true")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res := httptest.NewRecorder()
		env.e.ServeHTTP(res, req)
		if res.Code != 200 {
			t.Log(res.Body.String())
		}
		return res.Code
	}
	for n := 1; n <= 2; n++ {
		require.Equal(t, 200, send())
		rows, err := env.stores.Alerts.ListSummariesByProject(viewer, p, 20)
		require.NoError(t, err)
		require.Len(t, rows, n)
		require.Equal(t, env.inA.ID, rows[0].PageInstanceID)
		require.Equal(t, "alice mentioned you in "+env.inA.Title, rows[0].Title)
		full, err := env.stores.Alerts.GetByIDForProject(viewer, p, rows[0].ID)
		require.NoError(t, err)
		require.Equal(t, env.inA.ID, full.PageInstanceID)
	}
	require.Len(t, env.starts, 1)
	require.NoError(t, env.stores.ProjectAccess.SetMember(t.Context(), models.BootstrapUserID, p, member.UserID, ""))
	require.Equal(t, 400, send())
	rows, err := env.stores.Alerts.ListSummariesByProject(viewer, p, 20)
	require.NoError(t, err)
	require.Empty(t, rows)
}
