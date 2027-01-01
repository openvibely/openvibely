package filecontent

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGridTileCache(t *testing.T) {
	// Include independent color channels so even the compressed file exceeds the threshold.
	img := image.NewRGBA(image.Rect(0, 0, 480, 300))
	random := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < len(img.Pix); i += 4 {
		n := random.Uint32()
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(n), byte(n>>8), byte(n>>16), 255
	}
	path := filepath.Join(t.TempDir(), "tile.png")
	var cache ImageTiles
	var original bytes.Buffer
	require.NoError(t, png.Encode(&original, img))
	require.NoError(t, os.WriteFile(path, original.Bytes(), 0600))
	first, media := cache.Get(t.Context(), path)
	require.Equal(t, "image/jpeg", media)
	decoded, err := jpeg.Decode(bytes.NewReader(first))
	require.NoError(t, err)
	require.Equal(t, image.Rect(0, 0, tileEdge, tileEdge), decoded.Bounds())
	again, _ := cache.Get(t.Context(), path)
	require.Equal(t, first, again)
	stamp, err := os.Stat(path)
	require.NoError(t, err)
	// A transparent replacement must retain its alpha even on a cache hit.
	img.SetRGBA(240, 150, color.RGBA{})
	img.SetRGBA(241, 150, color.RGBA{})
	img.SetRGBA(240, 151, color.RGBA{})
	img.SetRGBA(241, 151, color.RGBA{})
	original.Reset()
	require.NoError(t, png.Encode(&original, img))
	require.NoError(t, os.WriteFile(path, original.Bytes(), 0600))
	require.NoError(t, os.Chtimes(path, stamp.ModTime(), stamp.ModTime()))
	second, media := cache.Get(t.Context(), path)
	require.Equal(t, "image/png", media)
	preview, err := png.Decode(bytes.NewReader(second))
	require.NoError(t, err)
	_, _, _, a := preview.At(tileEdge/2, tileEdge/2).RGBA()
	require.Less(t, a, uint32(0xffff))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	canceled, _ := cache.Get(ctx, path)
	require.Nil(t, canceled)
	require.NoError(t, os.Remove(path))
	removed, _ := cache.Get(t.Context(), path)
	require.Nil(t, removed)
}

func TestGridTileFallback(t *testing.T) {
	var src bytes.Buffer
	require.NoError(t, jpeg.Encode(&src, image.NewRGBA(image.Rect(0, 0, 500, 400)), nil))
	data, media := makeImageTile(src.Bytes())
	require.NotEmpty(t, data)
	require.Equal(t, "image/jpeg", media)
	for _, marker := range []string{"acTL", "\x01\x12\x00\x03", "\x12\x01\x03\x00"} {
		tile, _ := makeImageTile(append(src.Bytes(), marker...))
		require.Nil(t, tile)
	}
	for _, input := range [][]byte{nil, []byte("unsupported"), src.Bytes()[:len(src.Bytes())/2]} {
		tile, _ := makeImageTile(input)
		require.Nil(t, tile)
	}
}
