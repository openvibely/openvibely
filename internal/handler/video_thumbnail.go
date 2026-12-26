package handler

import (
	"context"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/pkg/filecontent"
)

type storedFile struct {
	path, name, media, task, execution, alert, project string
}

func (f storedFile) video() bool {
	return strings.HasPrefix(f.media, "video/") || strings.HasPrefix(filecontent.FileMediaType(f.name, nil), "video/")
}

type thumbnailResult struct {
	JPEG []byte `remote:"raw"`
}

// Resolve the owner on the owning machine. A client cannot select its own
// concurrency bucket or pass a local path to the decoder.
func (h *Handler) videoThumbnail(ctx context.Context, f storedFile) (thumbnailResult, error) {
	if !f.video() {
		return thumbnailResult{}, statusErr(http.StatusUnsupportedMediaType, "not a video")
	}
	if f.alert != "" {
		data, err := h.alertVideoThumbnails.Get(ctx, "alert/"+f.alert, f.path, func(work context.Context) error {
			_, err := h.storedFile(work, fileReadArgs{Kind: fileKindAlertAttachment, ID: f.alert, ProjectID: f.project})
			return err
		})
		if err != nil {
			return thumbnailResult{}, statusErr(http.StatusUnsupportedMediaType, "video preview unavailable")
		}
		return thumbnailResult{JPEG: data}, nil
	}
	if f.task == "" {
		task, err := h.execRepo.GetExecutionTaskID(ctx, f.execution)
		if err != nil || task == "" {
			return thumbnailResult{}, statusErr(http.StatusNotFound, "video owner not found")
		}
		f.task = task
	}
	data, err := h.taskSvc.VideoThumbnail(ctx, f.task, f.path)
	if err != nil {
		return thumbnailResult{}, statusErr(http.StatusUnsupportedMediaType, "video preview unavailable")
	}
	return thumbnailResult{JPEG: data}, nil
}

func init() {
	registerAction("file.video_thumbnail", func(h *Handler, ctx context.Context, a fileReadArgs) (string, authz.Permission, error) {
		if a.Kind == fileKindPending {
			return "", "", statusErr(http.StatusNotFound, "file not found")
		}
		_, err := h.storedFile(ctx, a)
		return a.ProjectID, authz.View, err
	}, func(h *Handler, ctx context.Context, a fileReadArgs) (thumbnailResult, error) {
		f, err := h.storedFile(ctx, a)
		if err != nil {
			return thumbnailResult{}, err
		}
		return h.videoThumbnail(ctx, f)
	})
}

func (h *Handler) serveStoredFile(c echo.Context, a fileReadArgs, f storedFile) error {
	// Only the small inspector grid requests a tile. The gallery uses the full
	// image at thumbnail=1 and downloads always use the original bytes.
	q := c.QueryParams()
	if c.Request().Method == http.MethodGet && q.Get("tile") == "1" && q.Get("thumbnail") == "1" &&
		q.Get("raw") != "1" && q.Get("view") != "1" && q.Get("download") != "1" &&
		c.Request().Header.Get("Range") == "" {
		if _, remote := remoteid.ServerOf(a.ID); !remote {
			if tile, media := h.imageTiles.Get(c.Request().Context(), f.path); tile != nil {
				c.Response().Header().Set("Cache-Control", "private, no-store")
				c.Response().Header().Set("X-Content-Type-Options", "nosniff")
				return c.Blob(http.StatusOK, media, tile)
			}
		}
	}
	if c.QueryParam("thumbnail") != "1" || !f.video() || c.QueryParam("download") == "1" || c.QueryParam("view") == "1" {
		return serveFile(c, h.sourceFor(a.Kind, a.ID, a.ProjectID, f.path), f.name)
	}
	// Branch before sourceFor opens even the first chunk of a remote original.
	ctx := c.Request().Context()
	var result thumbnailResult
	remote, err := h.remoteAct(ctx, a.ID, "file.video_thumbnail", a, &result)
	if !remote {
		result, err = h.videoThumbnail(ctx, f)
	}
	if err != nil {
		return actionHTTPError(err)
	}
	// Keep private previews separate across browser sessions.
	c.Response().Header().Add("Vary", "Cookie, Authorization")
	if f.alert == "" {
		c.Response().Header().Set("Cache-Control", "private, max-age=3600")
	}
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")
	return c.Blob(http.StatusOK, "image/jpeg", result.JPEG)
}
