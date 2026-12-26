package handler

import (
	"compress/gzip"
	"errors"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/pkg/filecontent"
	"github.com/openvibely/openvibely/web/templates/components"
	"golang.org/x/net/http/httpguts"
)

// serveFileContent is called only after the owner route authorizes this file.
// The original remains byte-for-byte intact; preview decoding is separate.
func serveFileContent(c echo.Context, path, name string) error {
	return serveFile(c, localFile(path), name)
}

func serveFile(c echo.Context, open fileSource, name string) error {
	f, err := open(c.Request().Context())
	if err != nil {
		var httpErr *echo.HTTPError
		if errors.As(actionHTTPError(err), &httpErr) && httpErr.Code != http.StatusNotFound {
			return httpErr
		}
		return echo.NewHTTPError(http.StatusNotFound, "file not found")
	}
	defer f.Close()
	if save, ok := c.Get(desktopSaveKey).(DesktopFileSaver); ok {
		canceled, err := save(c.Request().Context(), filepath.Base(name), f)
		if err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "Could not save the file. Please try again.").SetInternal(err)
		}
		return c.JSON(http.StatusOK, map[string]bool{"saved": !canceled, "canceled": canceled})
	}
	c.Response().Header().Set("Cache-Control", "private, no-store")
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")
	c.Response().Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data: blob:")
	if c.QueryParam("download") == "1" {
		c.Response().Header().Set(echo.HeaderContentDisposition, mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(name)}))
		http.ServeContent(c.Response(), c.Request(), name, f.modTime, f)
		return nil
	}
	sample := make([]byte, 512)
	n, _ := io.ReadFull(f, sample)
	media := filecontent.FileMediaType(name, sample[:n])
	ext := strings.ToLower(filepath.Ext(name))
	kind := components.FilePreviewKind(name)
	if ext == ".pdf" {
		media = "application/pdf"
	}
	if c.QueryParam("view") == "1" {
		c.Response().Header().Del("Content-Security-Policy")
		c.Response().Header().Set("Content-Type", "text/html; charset=utf-8")
		base := c.Request().URL.String()
		text := ""
		if kind == "docx" || kind == "text" || kind == "markdown" || kind == "html" || kind == "json" {
			data, err := readAllLimited(f, filecontent.MaxFileBytes)
			if err != nil {
				return components.FilePreview(name, "unknown", "", base).Render(c.Request().Context(), c.Response())
			}
			if kind == "docx" {
				doc, _, err := filecontent.DocxPreview(name, data)
				if err != nil {
					return echo.NewHTTPError(http.StatusUnprocessableEntity, err.Error())
				}
				return components.FileDocumentPreview(name, doc, components.FileURLMode(base, "download")).Render(c.Request().Context(), c.Response())
			}
			var ok bool
			text, ok = filecontent.DecodeAttachmentText(data)
			if !ok {
				kind = "unsupported-encoding"
			}
			if len(text) > 1500000 {
				if kind == "json" {
					kind = "text"
				}
				text = string([]rune(text)[:min(len([]rune(text)), 1500000)]) + "\n[Preview limited. Download the original for full contents.]"
			}
		}
		preview := components.FilePreview(name, kind, text, base)
		if kind == "json" && len(text) >= 32<<10 {
			h := c.Response().Header()
			h.Add("Vary", "Accept-Encoding, Sec-Fetch-Site, Sec-Fetch-Dest")
			if gzipJSONPreview(c.Request()) {
				h.Set("Content-Encoding", "gzip")
				out, _ := gzip.NewWriterLevel(c.Response(), gzip.BestCompression)
				err := preview.Render(c.Request().Context(), out)
				return errors.Join(err, out.Close())
			}
		}
		return preview.Render(c.Request().Context(), c.Response())
	}
	if c.QueryParam("thumbnail") == "1" && (ext == ".heic" || ext == ".heif") {
		data, err := readAllLimited(f, filecontent.MaxFileBytes)
		if err != nil {
			return err
		}
		preview, err := filecontent.NativeImagePreview(c.Request().Context(), data)
		if err != nil {
			return echo.NewHTTPError(http.StatusUnsupportedMediaType, err.Error())
		}
		return c.Blob(http.StatusOK, "image/jpeg", preview)
	}
	if ext == ".svg" {
		data, err := readAllLimited(f, 1<<20)
		if err != nil || !filecontent.IsSVG(name, data) {
			media = "text/plain"
		} else {
			media = "image/svg+xml"
		}
	}
	if ext == ".html" || ext == ".htm" {
		c.Response().Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline' blob:; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; connect-src 'none'; worker-src 'none'; frame-src 'none'; object-src 'none'; base-uri 'none'; form-action 'none'")
		c.Response().Header().Set("Referrer-Policy", "no-referrer")
		data, err := readAllLimited(f, filecontent.MaxFileBytes)
		if err != nil {
			return err
		}
		text, ok := filecontent.DecodeAttachmentText(data)
		if !ok {
			return echo.NewHTTPError(415, "HTML text encoding unavailable")
		}
		return c.Blob(http.StatusOK, "text/html; charset=utf-8", []byte(text))
	}
	if media == "" {
		media = "application/octet-stream"
	}
	c.Response().Header().Set("Content-Type", media)
	c.Response().Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": name}))
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	http.ServeContent(c.Response(), c.Request(), name, f.modTime, f)
	return nil
}

// JSON trees contain repeated markup. Only compress same-origin viewer fetches,
// leaving navigations, ranges and weighted encoding preferences untouched.
func gzipJSONPreview(r *http.Request) bool {
	h := r.Header
	enc := h.Values("Accept-Encoding")
	return r.Method == http.MethodGet && h.Get("Range") == "" && h.Get("Sec-Fetch-Site") == "same-origin" &&
		h.Get("Sec-Fetch-Dest") == "empty" && len(enc) == 1 && !strings.Contains(enc[0], ";") &&
		httpguts.HeaderValuesContainsToken(enc, "gzip")
}
