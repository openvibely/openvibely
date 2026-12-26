package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func xFormContext(e *echo.Echo, method, path string, values url.Values) echo.Context {
	req := bootstrapRequest(httptest.NewRequest(method, path, strings.NewReader(values.Encode())))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	return e.NewContext(req, httptest.NewRecorder())
}

func TestXQueuedInputRuntimeKeepsOriginProject(t *testing.T) {
	h, _, _, db := setupTestHandlerWithStores(t)
	p1 := createProject(t, h, "Queued X One")
	auth := db.XAuth
	contexts := db.XTaskContexts
	require.NoError(t, auth.Create(targetOwnerContext(t), &models.XAuthorizedUser{ProjectID: p1.ID, XUserID: "123"}))
	h.SetXRepositories(auth, contexts)
	input := models.ThreadInput{Source: models.TaskOriginX, ProjectID: p1.ID, XAccountID: "bot-account", XUserID: "123", XUsername: "alice", XConversationID: "conversation", XReplyToTweetID: "tweet"}
	require.Equal(t, "bot-account", channelReplyFromThreadInput(input).XAccountID)

	runtime := h.xRuntimeToolsForThreadInput("promoted-task", input)
	require.NotNil(t, runtime)
	require.True(t, runtime.HasDefinition("create_task"))
	require.False(t, runtime.HasDefinition("switch_project"))
}

func TestXAuthorizationCreateUsesExplicitFormProject(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetAuthMode(auth.AuthModeDisabled)
	p1 := createProject(t, h, "X Explicit One")
	p2 := createProject(t, h, "X Explicit Two")
	auth := db.XAuth
	h.SetXRepositories(auth, db.XTaskContexts)
	ctx := xFormContext(e, http.MethodPost, "/channels/x/authorized-users", url.Values{
		"project_id": {p2.ID}, "x_user_id": {"123"}, "x_username": {"alice"},
	})

	require.NoError(t, h.AddXAuthorizedUser(ctx))
	authorizedOne, err := auth.ListByProject(targetOwnerContext(t), p1.ID)
	require.NoError(t, err)
	require.Empty(t, authorizedOne)
	authorizedTwo, err := auth.ListByProject(targetOwnerContext(t), p2.ID)
	require.NoError(t, err)
	require.Len(t, authorizedTwo, 1)
	require.Equal(t, "123", authorizedTwo[0].XUserID)
	require.Equal(t, models.BootstrapUserID, authorizedTwo[0].ApplicationUserID)
	require.Equal(t, models.BootstrapUserID, authorizedTwo[0].VerifiedBy)
}

func TestXAuthorizationRequiresUserWithLogin(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	project := createProject(t, h, "X Login")
	h.SetAuthMode(auth.AuthModeLocal)
	h.SetXRepositories(db.XAuth, db.XTaskContexts)
	c := xFormContext(e, http.MethodPost, "/channels/x/authorized-users", url.Values{"project_id": {project.ID}, "x_user_id": {"123"}, "application_user_id": {"  "}})
	var httpErr *echo.HTTPError
	require.ErrorAs(t, h.AddXAuthorizedUser(c), &httpErr)
	require.Equal(t, http.StatusBadRequest, httpErr.Code)
	require.Contains(t, httpErr.Message, "application user ID")
	users, err := db.XAuth.ListByProject(targetOwnerContext(t), project.ID)
	require.NoError(t, err)
	require.Empty(t, users)
}

func TestXAuthorizationDeleteIsProjectScoped(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	p1 := createProject(t, h, "X One")
	p2 := createProject(t, h, "X Two")
	auth := db.XAuth
	h.SetXRepositories(auth, db.XTaskContexts)
	entry := &models.XAuthorizedUser{ProjectID: p1.ID, XUserID: "123", Username: "alice"}
	require.NoError(t, auth.Create(targetOwnerContext(t), entry))

	c := xFormContext(e, http.MethodDelete, "/channels/x/authorized-users/"+entry.ID, url.Values{})
	c.SetPath("/channels/x/authorized-users/:id")
	c.SetParamNames("id")
	c.SetParamValues(entry.ID)
	c.QueryParams().Set("project_id", p2.ID)
	err := h.RemoveXAuthorizedUser(c)
	var httpErr *echo.HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusNotFound, httpErr.Code)
	authorized, checkErr := auth.ListByProject(targetOwnerContext(t), p1.ID)
	require.NoError(t, checkErr)
	require.Len(t, authorized, 1)
	require.Equal(t, "123", authorized[0].XUserID)
}
