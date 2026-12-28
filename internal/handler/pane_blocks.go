package handler

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
	templateui "github.com/openvibely/openvibely/web/templates"
)

const paneBlocksHeader = "X-OV-Pane-Blocks"

func renderPaneBlocks(c echo.Context, ctx context.Context, component templ.Component) error {
	var buf bytes.Buffer
	if err := component.Render(ctx, &buf); err != nil {
		return err
	}
	parts, blocks := templateui.SplitPaneBlocks(buf.String(), 512)
	if len(blocks) == 0 {
		return c.HTMLBlob(http.StatusOK, buf.Bytes())
	}
	// Frame each block so two different boundaries never share an identifier.
	h := sha256.New()
	var size [8]byte
	for _, block := range blocks {
		binary.BigEndian.PutUint64(size[:], uint64(len(block)))
		h.Write(size[:])
		io.WriteString(h, block)
	}
	key := hex.EncodeToString(h.Sum(nil))
	if c.Request().Header.Get(paneBlocksHeader) == key {
		blocks = nil
	}
	header := c.Response().Header()
	header.Set(paneBlocksHeader, key)
	header.Add("Vary", paneBlocksHeader)
	body := struct {
		Parts  []string `json:"parts"`
		Blocks []string `json:"blocks,omitempty"`
	}{parts, blocks}
	return writePaneJSON(c, body)
}

func writePaneJSON(c echo.Context, body any) error {
	header := c.Response().Header()
	header.Set("Cache-Control", "private, no-store")
	header.Add("Vary", "Accept-Encoding")
	// Use only an explicit, unweighted browser offer. Proxies may already
	// compress the response or may strip Accept-Encoding.
	for _, token := range strings.Split(c.Request().Header.Get("Accept-Encoding"), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "gzip") {
			header.Set("Content-Encoding", "gzip")
			header.Set("Content-Type", "application/json")
			out, err := gzip.NewWriterLevel(c.Response(), gzip.BestSpeed)
			if err != nil {
				return err
			}
			if err := json.NewEncoder(out).Encode(body); err != nil {
				return err
			}
			return out.Close()
		}
	}
	return c.JSON(http.StatusOK, body)
}
