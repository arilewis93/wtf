package utils

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/disintegration/imaging"
	"github.com/stretchr/testify/require"
	"golang.org/x/image/tiff"
)

// claimPNG is the start of a PNG: what it claims to be, without the pixels.
func claimPNG(w, h uint32, depth, colour, interlace byte) []byte {
	ihdr := binary.BigEndian.AppendUint32([]byte("IHDR"), w)
	ihdr = append(binary.BigEndian.AppendUint32(ihdr, h), depth, colour, 0, 0, interlace)
	out := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\r"), ihdr...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(ihdr))
}

// claimJPEG is the same for a JPEG: before goes ahead of the frame header,
// sampling is each component's.
func claimJPEG(before string, frame byte, w, h uint16, ids string, sampling ...byte) []byte {
	out := append([]byte("\xff\xd8"), before...)
	out = append(out, 0xff, frame, 0, byte(8+3*len(sampling)), 8)
	out = binary.BigEndian.AppendUint16(out, h)
	out = binary.BigEndian.AppendUint16(out, w)
	out = append(out, byte(len(sampling)))
	for i, hv := range sampling {
		out = append(out, ids[i], hv, 0)
	}
	return append(out, 0xff, 0xda, 0, 2)
}

func claimWebP(chunk string, data []byte) []byte {
	out := append([]byte("RIFF\xff\x00\x00\x00WEBP"), chunk...)
	return append(append(binary.LittleEndian.AppendUint32(out, uint32(len(data))), data...), make([]byte, 64)...)
}

func claimBigWebP(flags byte, w, h uint32) []byte {
	w, h = w-1, h-1
	return claimWebP("VP8X", []byte{flags, 0, 0, 0, byte(w), byte(w >> 8), byte(w >> 16), byte(h), byte(h >> 8), byte(h >> 16)})
}

const (
	jfif  = "\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"
	adobe = "\xff\xee\x00\x0eAdobe\x00\x64\x00\x00\x00\x00\x00" // transform 0: plain RGB
	ycc   = "\x01\x02\x03\x04"
	// decoy is an APP1 holding what reads as the header of a small, simple picture.
	decoy = "\xff\xe1\x00\x15\xff\xc0\x00\x11\x08\x00\x08\x00\x08\x03\x01\x22\x00\x02\x11\x00\x03\x11\x00"
)

func pictureFits(t *testing.T, data []byte, plan PicturePlan) bool {
	t.Helper()
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	require.NoError(t, err)
	return pictureCost(data, cfg, format, plan) <= pictureBudget
}

func TestWhichPicturesAreOpened(t *testing.T) {
	plain := PicturePlan{Widths: []int{100}}
	small := PicturePlan{Widths: []int{100, 600}}
	hd := PicturePlan{Widths: []int{100}, Fit: 2560, Turn: true}
	s420, s444 := []byte{0x22, 0x11, 0x11}, []byte{0x11, 0x11, 0x11}
	for _, tt := range []struct {
		name string
		data []byte
		plan PicturePlan
		fits bool
	}{
		{"12 MP phone photo", claimJPEG(jfif, 0xc0, 4032, 3024, ycc, s420...), hd, true},
		{"24 MP phone photo", claimJPEG(jfif, 0xc0, 5712, 4284, ycc, s420...), hd, true},
		{"48 MP phone photo", claimJPEG(jfif, 0xc0, 8064, 6048, ycc, s420...), hd, true},
		{"48 MP phone photo on its side", claimJPEG(jfif, 0xc0, 6048, 8064, ycc, s420...), hd, true},
		{"50 MP phone photo", claimJPEG(jfif, 0xc0, 8160, 6120, ycc, s420...), hd, true},
		{"48 MP full colour", claimJPEG(jfif, 0xc0, 8064, 6048, ycc, s444...), small, true},
		{"48 MP progressive", claimJPEG(jfif, 0xc2, 8064, 6048, ycc, s420...), small, true},
		{"24 MP progressive in HD", claimJPEG(jfif, 0xc2, 5712, 4284, ycc, s420...), hd, true},
		{"200 MP phone photo", claimJPEG(jfif, 0xc0, 16320, 12240, ycc, s420...), plain, true},
		{"200 MP phone photo in HD", claimJPEG(jfif, 0xc0, 16320, 12240, ycc, s420...), hd, false},
		{"48 MP progressive full colour", claimJPEG(jfif, 0xc2, 8064, 6048, ycc, s444...), plain, false},
		{"the same behind a decoy", claimJPEG(decoy, 0xc2, 8064, 6048, ycc, s444...), plain, false},
		{"the same behind stray bytes", claimJPEG("\x00\xff\x00\xff\xd0\xff\xff", 0xc2, 8064, 6048, ycc, s444...), plain, false},
		{"48 MP phone photo behind stray bytes", claimJPEG("\x00\xff\x00\xff\xd0\xff\xff", 0xc0, 8064, 6048, ycc, s420...), hd, true},
		{"144 MP phone photo", claimJPEG(jfif, 0xc0, 12000, 12000, ycc, s420...), PicturePlan{Widths: []int{100}, Fit: 2560}, true},
		{"144 MP phone photo that is turned", claimJPEG(jfif, 0xc0, 12000, 12000, ycc, s420...), hd, false},
		{"100 MP plain RGB by its names", claimJPEG("", 0xc0, 10000, 10000, "RGB", s420...), plain, false},
		{"100 MP plain RGB by Adobe's word", claimJPEG(adobe, 0xc0, 10000, 10000, ycc, s420...), plain, false},
		{"48 MP phone photo that only mentions Adobe", claimJPEG(jfif+"\xff\xed\x00\x10Adobe\x00\x64\x00\x00\x00\x00\x00\x00\x00", 0xc0, 8064, 6048, ycc, s420...), hd, true},
		{"100 MP four inks", claimJPEG("", 0xc0, 10000, 10000, ycc, 0x11, 0x11, 0x11, 0x11), plain, false},
		{"the 1.1 MB file that took 1121 MB", claimPNG(11800, 11800, 16, 2, 0), plain, false},
		{"24 MP deep PNG", claimPNG(6000, 4000, 16, 2, 0), plain, true},
		{"48 MP deep PNG", claimPNG(8000, 6000, 16, 2, 0), plain, true},
		{"48 MP deep PNG in passes", claimPNG(8000, 6000, 16, 2, 1), plain, false},
		{"48 MP PNG", claimPNG(8000, 6000, 8, 6, 0), plain, true},
		{"100 MP PNG", claimPNG(10000, 10001, 8, 6, 0), plain, false},
		{"as large as a PNG can claim", claimPNG(1<<30, 1<<28, 8, 0, 0), plain, false},
		{"one dot wide and very tall", claimPNG(1, 65000, 8, 0, 0), plain, false},
		{"100 MP lossy webp", claimBigWebP(0, 10000, 10000), plain, true},
		{"100 MP webp you can see through", claimBigWebP(1<<4, 10000, 10000), plain, false},
		{"100 MP lossless webp", claimWebP("VP8L", []byte{0x2f, 0x0f, 0xe7, 0xc3, 0x09}), plain, false},
		{"100 MP lossless webp in a large box", append(claimBigWebP(0, 10000, 10000), "VP8L"...), plain, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.fits, pictureFits(t, tt.data, tt.plan))
		})
	}
}

func TestAPictureThatCannotFitIsRefusedUnopened(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := OpenPicture(t.Context(), claimPNG(11800, 11800, 16, 2, 0), PicturePlan{}, func(image.Image) error {
		t.Error("the picture was opened")
		return nil
	})
	runtime.ReadMemStats(&after)
	var refused pkgError.ValidationError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, 400, refused.StatusCode())
	require.Equal(t, "the picture is too large to open: 11800 x 11800. Send a smaller one", err.Error())
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20))
}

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

// Two that do not fit together take turns; small ones do not wait for each other.
func TestBigPicturesAreOpenedOneAtATime(t *testing.T) {
	big, small := heldPicture(t, pictureBudget), heldPicture(t, pictureBudget/4)

	letGo := big(t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, withPictureBudget(ctx, 1<<20, func() error { return nil }), context.DeadlineExceeded)
	letGo()

	first, second := small(t.Context()), small(t.Context())
	first()
	second()
	require.NoError(t, withPictureBudget(t.Context(), pictureBudget, func() error { return nil }), "all of it is free again")
}

func heldPicture(t *testing.T, cost int64) func(context.Context) (letGo func()) {
	return func(ctx context.Context) func() {
		open, closed, gone := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(gone)
			_ = withPictureBudget(ctx, cost, func() error { close(open); <-closed; return nil })
		}()
		select {
		case <-open:
		case <-time.After(5 * time.Second):
			t.Fatal("it never got its turn")
		}
		return func() { close(closed); <-gone }
	}
}

func TestAPictureThatPanicsGivesItsShareBack(t *testing.T) {
	require.Panics(t, func() {
		_ = withPictureBudget(t.Context(), pictureBudget, func() error { panic("broken picture") })
	})
	require.NoError(t, withPictureBudget(t.Context(), pictureBudget, func() error { return nil }))
}

func TestTheGroupPhotoIsHeldToTheSameLimit(t *testing.T) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("photo", "p.png")
	require.NoError(t, err)
	_, _ = part.Write(claimPNG(11800, 11800, 16, 2, 0))
	require.NoError(t, form.Close())
	req := httptest.NewRequest("POST", "/", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	_, header, err := req.FormFile("photo")
	require.NoError(t, err)

	_, err = ProcessGroupPhoto(t.Context(), header)
	var refused pkgError.ValidationError
	require.True(t, errors.As(err, &refused), "%v", err)
}
