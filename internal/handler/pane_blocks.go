package handler

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
)

const paneBlocksHeader = "X-OV-Pane-Blocks"

// Split only the large repeated script and style spans. The client joins
// alternating pieces before parsing, so this needs no HTML normalization.
func splitPaneBlocks(html string) (parts, blocks []string) {
	start := 0
	for i := 0; i < len(html); i++ {
		if html[i] != '<' {
			continue
		}
		var end string
		switch {
		case strings.HasPrefix(html[i:], "<script"):
			end = "</script>"
		case strings.HasPrefix(html[i:], "<style"):
			end = "</style>"
		default:
			continue
		}
		n := strings.Index(html[i:], end)
		if n < 0 {
			break
		}
		n += len(end)
		if n >= 512 {
			parts = append(parts, html[start:i])
			blocks = append(blocks, html[i:i+n])
			start = i + n
		}
		i += n - 1
	}
	return append(parts, html[start:]), blocks
}

func renderPaneBlocks(c echo.Context, ctx context.Context, component templ.Component) error {
	var buf bytes.Buffer
	if err := component.Render(ctx, &buf); err != nil {
		return err
	}
	parts, blocks := splitPaneBlocks(buf.String())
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
	requested := c.Request().Header.Get(paneBlocksHeader)
	level := gzip.BestSpeed
	if requested == key {
		blocks = nil
	} else if list, ok := strings.CutPrefix(requested, "init:"); ok && len(list) <= 96*45 && c.Request().Header.Get("X-Task-Pane") == "1" {
		// Match the server-rendered bytes. Never echo supplied markup or use a
		// client-provided digest as an identifier for different content.
		known := make(map[string]bool)
		for _, id := range strings.Split(list, ",") {
			known[id] = true
		}
		for i, block := range blocks {
			digest := sha256.Sum256([]byte(block))
			id := base64.StdEncoding.EncodeToString(digest[:])
			if known[id] {
				blocks[i] = id
			}
		}
		level = gzip.DefaultCompression
	}
	header := c.Response().Header()
	header.Set("Cache-Control", "private, no-store")
	header.Set(paneBlocksHeader, key)
	header.Add("Vary", "Accept-Encoding, "+paneBlocksHeader)
	body := struct {
		Parts  []string `json:"parts"`
		Blocks []string `json:"blocks,omitempty"`
	}{parts, blocks}
	// Use only an explicit, unweighted browser offer. Proxies may already
	// compress the response or may strip Accept-Encoding.
	for _, token := range strings.Split(c.Request().Header.Get("Accept-Encoding"), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "gzip") {
			header.Set("Content-Encoding", "gzip")
			header.Set("Content-Type", "application/json")
			out, err := gzip.NewWriterLevel(c.Response(), level)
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
