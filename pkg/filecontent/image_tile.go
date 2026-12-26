package filecontent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/image/draw"
)

// A grid thumbnail is a fallback-friendly optimization. A miss for unsupported
// media, metadata or dimensions always leaves the original available.
const (
	tileEdge      = 240
	maxTileInput  = 8 << 20
	maxTilePixels = 8 << 20
	maxTileBytes  = 256 << 10
)

// Keep at most two independent decodes active across all requests.
var tileSlots = make(chan struct{}, 2)

// ImageTiles stores at most 32 small previews per server. The source bytes are
// read only after authorization on each request, so replacement or deletion
// cannot return stale results even if the path and modification time match.
type ImageTiles struct {
	mu      sync.Mutex
	entries [32]imageTile
}

type imageTile struct {
	digest [sha256.Size]byte
	data   []byte
	media  string
}

func (cache *ImageTiles) Get(ctx context.Context, path string) ([]byte, string) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg":
	default:
		return nil, ""
	}
	select {
	case tileSlots <- struct{}{}:
		defer func() { <-tileSlots }()
	case <-ctx.Done():
		return nil, ""
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ""
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() < 64<<10 || stat.Size() > maxTileInput {
		return nil, ""
	}
	src := make([]byte, stat.Size())
	if _, err := io.ReadFull(f, src); err != nil || ctx.Err() != nil {
		return nil, ""
	}
	digest := sha256.Sum256(src)
	slot := &cache.entries[int(digest[0])%len(cache.entries)]
	cache.mu.Lock()
	hit := *slot
	cache.mu.Unlock()
	if hit.digest == digest {
		return hit.data, hit.media
	}
	data, media := makeImageTile(src)
	if data == nil || len(data) >= len(src) || len(data) > maxTileBytes {
		return nil, ""
	}
	cache.mu.Lock()
	*slot = imageTile{digest: digest, data: bytes.Clone(data), media: media}
	cache.mu.Unlock()
	return data, media
}

func makeImageTile(src []byte) ([]byte, string) {
	// Keep the browser's handling of animation and orientation metadata.
	// A conservative search for APNG frame control and the EXIF orientation
	// SHORT entry (0x0112) in either byte order can only cause extra fallback.
	if bytes.Contains(src, []byte("acTL")) || bytes.Contains(src, []byte{0x01, 0x12, 0, 3}) || bytes.Contains(src, []byte{0x12, 0x01, 3, 0}) {
		return nil, ""
	}
	r := bytes.NewReader(src)
	cfg, format, err := image.DecodeConfig(r)
	if err != nil || (format != "jpeg" && format != "png") || cfg.Height < 1 || cfg.Width < 1 || cfg.Width > maxTilePixels/cfg.Height || min(cfg.Width, cfg.Height) <= tileEdge {
		return nil, ""
	}
	r.Seek(0, io.SeekStart)
	original, _, err := image.Decode(r)
	if err != nil {
		return nil, ""
	}
	// The grid uses square tiles with a centered object-fit: cover crop.
	edge := min(cfg.Width, cfg.Height)
	x, y := (cfg.Width-edge)/2, (cfg.Height-edge)/2
	tile := image.NewRGBA(image.Rect(0, 0, tileEdge, tileEdge))
	draw.ApproxBiLinear.Scale(tile, tile.Bounds(), original, image.Rect(x, y, x+edge, y+edge), draw.Src, nil)
	var buf bytes.Buffer
	media := "image/jpeg"
	if tile.Opaque() {
		err = jpeg.Encode(&buf, tile, &jpeg.Options{Quality: 85})
	} else {
		media = "image/png"
		enc := png.Encoder{CompressionLevel: png.BestSpeed}
		err = enc.Encode(&buf, tile)
	}
	if err != nil {
		return nil, ""
	}
	return buf.Bytes(), media
}
