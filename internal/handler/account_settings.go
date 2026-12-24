package handler

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image/jpeg"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/templates/pages"
)

// Search appears for multiple memberships. Leave CreatePath empty until
// the user can create an organization on this instance.
type organizationMenu struct {
	CreatePath  string                       `json:"create_path"`
	Memberships []organizationMenuMembership `json:"memberships,omitempty"`
}

type organizationMenuMembership struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

func (h *Handler) accountIdentity(c echo.Context, p models.Principal, extra map[string]any) error {
	ctx := c.Request().Context()
	org, err := h.organizationSvc.Store.Organization(ctx)
	if err != nil {
		return err
	}
	prefs, err := h.organizationSvc.Store.Preferences(ctx, p.UserID, []string{persistence.ProfilePhotoKey})
	if err != nil {
		return err
	}
	data := map[string]any{"authenticated": h.authEnabled(), "user_id": p.UserID, "org_id": p.OrgID, "org_name": org.Name, "role": p.Role, "username": p.Username, "display": p.DisplayName, "photo": prefs[persistence.ProfilePhotoKey]}
	data["org_menu"] = organizationMenu{
		Memberships: []organizationMenuMembership{{ID: p.OrgID, Name: org.Name, Role: string(p.Role)}},
	}
	for k, v := range extra {
		data[k] = v
	}
	return c.JSON(http.StatusOK, data)
}

func (h *Handler) AccountSettings(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	ctx := c.Request().Context()
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || h.organizationSvc == nil {
		return echo.NewHTTPError(http.StatusUnauthorized)
	}
	if c.Request().Method == http.MethodPost {
		return h.saveAccount(c, p)
	}
	id, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	local := h.authMode == auth.AuthModeLocal
	if isHTMX(c) {
		return render(c, http.StatusOK, pages.AccountSettingsContent(p, local))
	}
	projects, err := h.projectSvc.ListSelectorOptions(ctx)
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, pages.AccountSettingsPage(projects, id, p, local))
}

// The client crops to a small square. Bound dimensions before decoding and
// re-encode the pixels so arbitrary uploads and image metadata aren't retained.
func accountPhoto(encoded string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil || config.Width != config.Height || config.Width > 160 {
		return "", errors.New("invalid photo size")
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	if err = jpeg.Encode(&out, img, &jpeg.Options{Quality: 88}); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(out.Bytes()), nil
}

func (h *Handler) saveAccount(c echo.Context, p models.Principal) error {
	if err := requireOrgSameOrigin(c); err != nil {
		return err
	}
	req := c.Request()
	req.Body = http.MaxBytesReader(c.Response(), req.Body, 128<<10)
	if err := req.ParseForm(); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "Could not read account details.")
	}
	form := req.PostForm
	if form.Get("user_id") != p.UserID {
		return echo.NewHTTPError(http.StatusForbidden, "Account changed. Reload the page.")
	}
	switch form.Get("action") {
	case "profile":
		name := strings.TrimSpace(form.Get("display_name"))
		if !utf8.ValidString(name) || utf8.RuneCountInString(name) > 64 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return echo.NewHTTPError(http.StatusBadRequest, "Use a display name of up to 64 characters.")
		}
		if name == "" {
			name = p.Username
		}
		var photo *string
		if form.Has("photo") {
			value := form.Get("photo")
			if value != "" {
				var err error
				value, err = accountPhoto(value)
				if err != nil {
					return echo.NewHTTPError(http.StatusBadRequest, "Choose a valid profile picture.")
				}
			}
			photo = &value
		}
		if err := h.organizationSvc.Store.UpdateProfile(req.Context(), p.UserID, name, photo); err != nil {
			return orgActionError(err)
		}
	case "password":
		if h.authMode != auth.AuthModeLocal {
			return echo.NewHTTPError(http.StatusForbidden, "Password changes require a local account.")
		}
		cookie, err := req.Cookie(h.authCfg.CookieName)
		if err != nil {
			return echo.NewHTTPError(http.StatusUnauthorized)
		}
		if form.Get("password") != form.Get("confirm") {
			return echo.NewHTTPError(http.StatusBadRequest, "New passwords do not match.")
		}
		err = h.organizationSvc.ChangePassword(req.Context(), p, h.orgAttemptKey(c), cookie.Value, form.Get("current"), form.Get("password"))
		switch {
		case errors.Is(err, service.ErrOrgCredentials):
			return echo.NewHTTPError(http.StatusBadRequest, "Choose a different password with at least 12 characters and at most 72 bytes.")
		case errors.Is(err, service.ErrOrgLogin):
			return echo.NewHTTPError(http.StatusBadRequest, "Current password is incorrect.")
		case errors.Is(err, service.ErrOrgRateLimited):
			return echo.NewHTTPError(http.StatusTooManyRequests, "Too many attempts. Try again later.")
		case err != nil:
			return orgActionError(err)
		}
	default:
		return echo.NewHTTPError(http.StatusBadRequest, "Unknown account action.")
	}
	return c.NoContent(http.StatusNoContent)
}
