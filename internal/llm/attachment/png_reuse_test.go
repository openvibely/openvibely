package attachment

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"

	webpcodec "github.com/gen2brain/webp"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

// Local screenshot-like panels with deterministic fine detail. Fixture creation
// and path qualification stay outside benchmark timers.
func detailedPNG(t testing.TB, w, h int) InputFile {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewSource(1711))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if y%2 != 0 {
				img.SetNRGBA(x, y, img.NRGBAAt(x, y-1))
				continue
			}
			if x%2 != 0 {
				img.SetNRGBA(x, y, img.NRGBAAt(x-1, y))
				continue
			}
			v := uint8(rng.Intn(16)) * 3
			img.SetNRGBA(x, y, color.NRGBA{v + uint8((x/300)%3)*30, v + uint8((x/300)%3)*30, v + uint8((x/300)%3)*30, 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	require.LessOrEqual(t, buf.Len(), 10<<20)
	return InputFile{Name: "screenshot.png", MediaType: "image/png", Data: buf.Bytes()}
}

func qualifyPNG(t testing.TB, input InputFile, profile models.ImageResizeProfile) {
	t.Helper()
	cfg, err := png.DecodeConfig(bytes.NewReader(input.Data))
	require.NoError(t, err)
	prepared, _, err := prepareImageWithConfig(input, profile, limitsFor(profile), cfg, "png")
	require.NoError(t, err)
	require.Equal(t, "image/png", prepared.MediaType)
	require.Greater(t, len(prepared.Data), softImageByteLimit)
	require.LessOrEqual(t, len(prepared.Data), limitsFor(profile).bytes)
	require.Equal(t, byte(2), prepared.Data[25], "ordinary truecolor PNG, not palette")
	t.Logf("source=%d prepared=%d", len(input.Data), len(prepared.Data))
}

func BenchmarkPNGPreparation(b *testing.B) {
	input := detailedPNG(b, 3000, 2000)
	small := detailedPNG(b, 160, 100)
	for _, profile := range []models.ImageResizeProfile{models.ImageResize1568, models.ImageResize2000} {
		b.Run(string(profile), func(b *testing.B) {
			qualifyPNG(b, input, profile)
			b.Run("prepare", func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					_, err := prepareImage(input, profile)
					if err != nil {
						b.Fatal(err)
					}
				}
			})
			for _, count := range []int{1, 4} {
				b.Run(fmt.Sprintf("batch%d", count), func(b *testing.B) {
					path := filepath.Join(b.TempDir(), input.Name)
					require.NoError(b, os.WriteFile(path, input.Data, 0600))
					atts := make([]models.Attachment, count)
					for i := range atts {
						atts[i] = models.Attachment{FileName: input.Name, FilePath: path}
					}
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						_, err := ModelInputsWithProfile(context.Background(), atts, profile)
						if err != nil {
							b.Fatal(err)
						}
					}
				})
			}
			b.Run("small", func(b *testing.B) {
				require.LessOrEqual(b, len(small.Data), softImageByteLimit)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					_, err := prepareImage(small, profile)
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

func TestPreparedPNGRasterEquivalence(t *testing.T) {
	input := detailedPNG(t, 3000, 2000)
	for _, kind := range []string{"opaque", "transparent", "16bit"} {
		t.Run(kind, func(t *testing.T) {
			variant := input
			if kind != "opaque" {
				decoded, err := png.Decode(bytes.NewReader(input.Data))
				require.NoError(t, err)
				var img image.Image
				if kind == "transparent" {
					dst := image.NewNRGBA(decoded.Bounds())
					for y := 0; y < dst.Rect.Dy(); y++ {
						for x := 0; x < dst.Rect.Dx(); x++ {
							c := color.NRGBAModel.Convert(decoded.At(x, y)).(color.NRGBA)
							c.A = []uint8{0, 80, 255}[(x/300)%3]
							dst.SetNRGBA(x, y, c)
						}
					}
					img = dst
				} else {
					dst := image.NewNRGBA64(decoded.Bounds())
					for y := 0; y < dst.Rect.Dy(); y++ {
						for x := 0; x < dst.Rect.Dx(); x++ {
							c := color.NRGBA64Model.Convert(decoded.At(x, y)).(color.NRGBA64)
							c.A = []uint16{0, 20560, 65535}[(x/300)%3]
							dst.SetNRGBA64(x, y, c)
						}
					}
					img = dst
				}
				var buf bytes.Buffer
				require.NoError(t, png.Encode(&buf, img))
				variant.Data = buf.Bytes()
			}
			variant.Data = slices.Insert(bytes.Clone(variant.Data), 33, pngTestProfile(t, "RGB ")...)
			require.LessOrEqual(t, len(variant.Data), 10<<20)
			for _, profile := range []models.ImageResizeProfile{models.ImageResize1568, models.ImageResize2000} {
				t.Run(string(profile), func(t *testing.T) {
					cfg, err := png.DecodeConfig(bytes.NewReader(variant.Data))
					require.NoError(t, err)
					prepared, raster, err := prepareImageWithConfig(variant, profile, limitsFor(profile), cfg, "png")
					require.NoError(t, err)
					require.NotNil(t, raster)
					require.Greater(t, len(prepared.Data), softImageByteLimit)
					require.LessOrEqual(t, len(prepared.Data), limitsFor(profile).bytes)
					decoded, err := png.Decode(bytes.NewReader(prepared.Data))
					require.NoError(t, err)
					require.IsType(t, decoded, raster, "preserve the JPEG encoder's pixel-format fast path")
					require.Equal(t, decoded.Bounds(), raster.Bounds())
					// Compare stored straight RGB as well as alpha, including hidden colors.
					for y := 0; y < raster.Bounds().Dy(); y++ {
						for x := 0; x < raster.Bounds().Dx(); x++ {
							want := color.NRGBAModel.Convert(decoded.At(x, y))
							got := color.NRGBAModel.Convert(raster.At(x, y))
							if want != got {
								t.Fatalf("pixel (%d,%d): %v != %v", x, y, want, got)
							}
						}
					}
					encoded := bytes.Clone(prepared.Data)
					want := applyCompressionTarget(prepared, nil)
					got := applyCompressionTarget(prepared, raster)
					require.Equal(t, want, got, "same candidate selection, metadata and provider bytes")
					require.Equal(t, encoded, prepared.Data, "alpha discard must not mutate encoded fallback")
					require.NotEmpty(t, jpegProfileSegments(got.Data, false))
					actual, err := prepareImage(variant, profile)
					require.NoError(t, err)
					require.Equal(t, want, actual)
					if kind == "opaque" {
						path := filepath.Join(t.TempDir(), variant.Name)
						require.NoError(t, os.WriteFile(path, variant.Data, 0600))
						atts := make([]models.Attachment, 4)
						for i := range atts {
							atts[i] = models.Attachment{FileName: variant.Name, FilePath: path}
						}
						batch, err := ModelInputsWithProfile(context.Background(), atts, profile)
						require.NoError(t, err)
						require.Len(t, batch, 4)
						for _, item := range batch {
							require.Equal(t, want, item)
						}
					}
					// A corrupt IDAT would make the decode fallback return the PNG.
					// Supplying the retained raster must bypass that decode entirely.
					corrupt := prepared
					corrupt.Data = bytes.Clone(prepared.Data)
					idat := bytes.Index(corrupt.Data, []byte("IDAT"))
					require.Greater(t, idat, 0)
					corrupt.Data[idat+4] ^= 0xff
					require.Equal(t, corrupt, applyCompressionTarget(corrupt, nil))
					require.Equal(t, got, applyCompressionTarget(corrupt, raster))
				})
			}
		})
	}
}

func TestPreparedPNGRasterFallbacks(t *testing.T) {
	small := detailedPNG(t, 160, 100)
	large := detailedPNG(t, 3000, 2000)
	for _, profile := range []models.ImageResizeProfile{models.ImageResize1568, models.ImageResize2000, models.ImageResize6000} {
		for _, input := range []InputFile{small, large} {
			cfg, err := png.DecodeConfig(bytes.NewReader(input.Data))
			require.NoError(t, err)
			prepared, raster, err := prepareImageWithConfig(input, profile, limitsFor(profile), cfg, "png")
			require.NoError(t, err)
			if cfg.Width == 160 || profile == models.ImageResize6000 {
				require.Nil(t, raster)
			}
			if cfg.Width == 160 {
				require.Equal(t, input, prepared)
			}
		}
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(large.Data))
	require.NoError(t, err)
	// Derive a palette limit from the actual resized pixels so this test does
	// not depend on platform-specific scaling/PNG compression ratios.
	ordinary, _, err := prepareImageWithConfig(large, models.ImageResize2000, limitsFor(models.ImageResize2000), cfg, "png")
	require.NoError(t, err)
	pixels, err := png.Decode(bytes.NewReader(ordinary.Data))
	require.NoError(t, err)
	var palette bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestCompression}
	require.NoError(t, encoder.Encode(&palette, buildPNGPalette(pixels)))
	paletteLimit := palette.Len()
	require.Less(t, paletteLimit, len(ordinary.Data))
	// Exercise palette selection and then the final hard-limit JPEG fallback.
	for _, limit := range []int{paletteLimit, 10000} {
		limits := limitsFor(models.ImageResize2000)
		limits.bytes = limit
		prepared, raster, err := prepareImageWithConfig(large, models.ImageResize2000, limits, cfg, "png")
		require.NoError(t, err)
		require.Nil(t, raster)
		if limit == paletteLimit {
			require.Equal(t, "image/png", prepared.MediaType)
			require.Equal(t, byte(3), prepared.Data[25])
		} else {
			require.Equal(t, "image/jpeg", prepared.MediaType)
		}
	}
}

func TestCompressionRasterSoftThreshold(t *testing.T) {
	input := detailedPNG(t, 160, 100)
	for _, size := range []int{softImageByteLimit - 1, softImageByteLimit, softImageByteLimit + 1} {
		prepared := input
		prepared.Data = append(bytes.Clone(input.Data), make([]byte, size-len(input.Data))...)
		raster, err := png.Decode(bytes.NewReader(input.Data))
		require.NoError(t, err)
		require.Equal(t, applyCompressionTarget(prepared, nil), applyCompressionTarget(prepared, raster))
	}
}

func TestPNGReuseCorruptInput(t *testing.T) {
	for _, profile := range []models.ImageResizeProfile{models.ImageResize1568, models.ImageResize2000} {
		got, err := prepareImage(InputFile{Data: []byte("invalid")}, profile)
		require.NoError(t, err)
		require.Equal(t, "text/plain", got.MediaType)
		input := detailedPNG(t, 3000, 2000)
		input.Data[bytes.Index(input.Data, []byte("IDAT"))+4] ^= 0xff
		got, err = prepareImage(input, profile)
		require.NoError(t, err)
		require.Equal(t, "text/plain", got.MediaType)
	}
}

func TestPreparedRasterOtherFormats(t *testing.T) {
	// A resized, low-detail image exercises format routing without large fixtures.
	src := image.NewNRGBA(image.Rect(0, 0, 6400, 16))
	for _, format := range []string{"png", "gif", "jpeg", "webp"} {
		t.Run(format, func(t *testing.T) {
			var buf bytes.Buffer
			switch format {
			case "png":
				require.NoError(t, png.Encode(&buf, src))
			case "gif":
				require.NoError(t, gif.Encode(&buf, src, nil))
			case "jpeg":
				require.NoError(t, jpeg.Encode(&buf, src, nil))
			case "webp":
				require.NoError(t, webpcodec.Encode(&buf, src, webpcodec.Options{Lossless: true}))
			}
			cfg, _, err := image.DecodeConfig(bytes.NewReader(buf.Bytes()))
			require.NoError(t, err)
			for _, profile := range []models.ImageResizeProfile{models.ImageResize1568, models.ImageResize2000, models.ImageResize6000} {
				_, raster, err := prepareImageWithConfig(InputFile{Data: buf.Bytes(), MediaType: "image/" + format}, profile, limitsFor(profile), cfg, format)
				require.NoError(t, err)
				require.Nil(t, raster)
			}
		})
	}
}
