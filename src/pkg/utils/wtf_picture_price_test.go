//go:build !race

// A race build allocates more than a real one, so it says nothing here.

package utils

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"runtime"
	"testing"

	"github.com/disintegration/imaging"
	"github.com/stretchr/testify/require"
	"golang.org/x/image/tiff"
)

// What a picture is said to cost must cover what opening it takes.
func TestThePriceOfAPictureCoversWhatItTakes(t *testing.T) {
	const w, h = 1600, 1200
	rgba, deep, grey := image.NewNRGBA(image.Rect(0, 0, w, h)), image.NewNRGBA64(image.Rect(0, 0, w, h)), image.NewGray(image.Rect(0, 0, w, h))
	for i := range rgba.Pix {
		rgba.Pix[i] = byte(i * i >> 7)
	}
	for i := range deep.Pix {
		deep.Pix[i] = byte(i >> 9)
	}
	deep.Set(0, 0, color.NRGBA64{A: 7})
	made := func(encode func(*bytes.Buffer) error) []byte {
		var b bytes.Buffer
		require.NoError(t, encode(&b))
		return b.Bytes()
	}
	for name, data := range map[string][]byte{
		"jpeg":      made(func(b *bytes.Buffer) error { return jpeg.Encode(b, rgba, nil) }),
		"grey jpeg": made(func(b *bytes.Buffer) error { return jpeg.Encode(b, grey, nil) }),
		"png":       made(func(b *bytes.Buffer) error { return png.Encode(b, rgba) }),
		"deep png":  made(func(b *bytes.Buffer) error { return png.Encode(b, deep) }),
		"gif":       made(func(b *bytes.Buffer) error { return gif.Encode(b, rgba, nil) }),
		"bmp":       made(func(b *bytes.Buffer) error { return imaging.Encode(b, rgba, imaging.BMP) }),
		"tiff":      made(func(b *bytes.Buffer) error { return imaging.Encode(b, rgba, imaging.TIFF) }),
		"deep tiff": made(func(b *bytes.Buffer) error {
			return tiff.Encode(b, deep, &tiff.Options{Compression: tiff.Deflate})
		}),
	} {
		t.Run(name, func(t *testing.T) {
			cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
			require.NoError(t, err)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, _, err = image.Decode(bytes.NewReader(data))
			runtime.ReadMemStats(&after)
			require.NoError(t, err)
			// The decoders' own tables are a fixed size, whatever the picture.
			const tables = 512 << 10
			require.LessOrEqual(t, int64(after.TotalAlloc-before.TotalAlloc), pictureCost(data, cfg, format, PicturePlan{})+tables)
		})
	}
}
