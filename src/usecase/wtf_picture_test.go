package usecase

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/disintegration/imaging"
	"github.com/stretchr/testify/require"
)

func useSendFolder(t *testing.T) string {
	t.Helper()
	was := config.PathSendItems
	config.PathSendItems = t.TempDir()
	t.Cleanup(func() { config.PathSendItems = was })
	return config.PathSendItems
}

func pictureSize(t *testing.T, path string) image.Point {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	require.NoError(t, err)
	return image.Pt(cfg.Width, cfg.Height)
}

// hugePNG claims 11800 x 11800 at 16 bits, which takes 1.1 GB to open.
func hugePNG() []byte {
	ihdr := binary.BigEndian.AppendUint32([]byte("IHDR"), 11800)
	ihdr = append(binary.BigEndian.AppendUint32(ihdr, 11800), 16, 2, 0, 0, 0)
	out := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\r"), ihdr...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(ihdr))
}

func TestAPictureTooLargeToOpenIsRefusedWhereverItIsSent(t *testing.T) {
	dir := useSendFolder(t)
	path := filepath.Join(t.TempDir(), "huge.png")
	require.NoError(t, os.WriteFile(path, hugePNG(), 0600))
	out := filepath.Join(dir, "out.png")

	for name, open := range map[string]func() error{
		"image":            func() error { _, err := prepareImageFiles(t.Context(), path, "a.png", false, false); return err },
		"compressed image": func() error { _, err := prepareImageFiles(t.Context(), path, "a.png", true, false); return err },
		"HD image":         func() error { _, err := prepareImageFiles(t.Context(), path, "a.png", false, true); return err },
		"sticker":          func() error { _, err := saveStickerPNG(t.Context(), path, out); return err },
		"avatar":           func() error { _, err := squareAvatar(t.Context(), bytes.NewReader(hugePNG())); return err },
		"webp from a URL": func() error {
			err := saveWebPAsPNG(t.Context(), hugePNG(), out)
			return pictureError(err, "x")
		},
		"video thumbnail": func() error { return pictureError(savePictureThumbnail(t.Context(), path, out), "x") },
	} {
		t.Run(name, func(t *testing.T) {
			err := open()
			// The bare type: what answers requests does not look inside a wrapped error.
			require.IsType(t, pkgError.ValidationError(""), err)
			require.ErrorContains(t, err, "too large to open: 11800 x 11800")
		})
	}
	// A document is still sent, without a thumbnail.
	require.Nil(t, generateDocumentThumbnail(t.Context(), hugePNG(), "huge.png", "image/png"))
	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, left)
}

func TestARefusalIsPassedOnBare(t *testing.T) {
	refused := pkgError.ValidationError("too large")
	require.Equal(t, refused, pictureError(fmt.Errorf("opening: %w", refused), "x"))
	require.Equal(t, pkgError.InternalServerError("x"), pictureError(errors.New("no"), "x"))
}

func TestAPictureThatIsNotOneIsStillAServerError(t *testing.T) {
	useSendFolder(t)
	path := filepath.Join(t.TempDir(), "a.png")
	require.NoError(t, os.WriteFile(path, []byte("not a picture"), 0600))
	_, err := prepareImageFiles(t.Context(), path, "a.png", false, false)
	require.IsType(t, pkgError.InternalServerError(""), err)
	require.ErrorContains(t, err, "Failed to open image file")
	_, err = saveStickerPNG(t.Context(), path, path+".out.png")
	require.IsType(t, pkgError.InternalServerError(""), err)
	require.ErrorContains(t, err, "failed to open image for sticker conversion")
}

func TestOrdinaryPicturesAreMadeAsBefore(t *testing.T) {
	dir := useSendFolder(t)
	src := image.NewNRGBA(image.Rect(0, 0, 1200, 800))
	var data bytes.Buffer
	require.NoError(t, png.Encode(&data, src))
	path := filepath.Join(t.TempDir(), "a.png")
	require.NoError(t, os.WriteFile(path, data.Bytes(), 0600))

	made, err := prepareImageFiles(t.Context(), path, "a.png", true, false)
	require.NoError(t, err)
	require.Equal(t, image.Pt(600, 400), pictureSize(t, made.image))
	require.Equal(t, image.Pt(100, 67), pictureSize(t, made.thumbnail))
	require.ElementsMatch(t, []string{made.image, made.thumbnail}, made.files)

	made, err = prepareImageFiles(t.Context(), path, "a.png", false, false)
	require.NoError(t, err)
	require.Equal(t, path, made.image)
	require.Equal(t, []string{made.thumbnail}, made.files)

	size, err := saveStickerPNG(t.Context(), path, filepath.Join(dir, "s.png"))
	require.NoError(t, err)
	require.Equal(t, image.Pt(512, 341), size)
	require.Equal(t, size, pictureSize(t, filepath.Join(dir, "s.png")))

	avatar, err := squareAvatar(t.Context(), bytes.NewReader(data.Bytes()))
	require.NoError(t, err)
	img, err := imaging.Decode(bytes.NewReader(avatar))
	require.NoError(t, err)
	require.Equal(t, image.Pt(640, 640), img.Bounds().Size())

	require.NotEmpty(t, generateDocumentThumbnail(t.Context(), data.Bytes(), "a.png", "image/png"))
}

func TestWebPPictures(t *testing.T) {
	needTools(t, "ffmpeg", "webpmux", "dwebp")
	dir := useSendFolder(t)
	in := filepath.Join(t.TempDir(), "in.png")
	require.NoError(t, imaging.Save(imaging.New(64, 48, color.NRGBA{R: 200, A: 255}), in))
	still, moving := in+".webp", in+".anim.webp"
	require.NoError(t, exec.Command("ffmpeg", "-v", "error", "-i", in, still).Run())
	require.NoError(t, exec.Command("webpmux", "-frame", still, "+100", "-frame", still, "+100", "-o", moving).Run())

	data, err := os.ReadFile(still)
	require.NoError(t, err)
	out := filepath.Join(dir, "out.png")
	require.NoError(t, saveWebPAsPNG(t.Context(), data, out))
	require.Equal(t, image.Pt(64, 48), pictureSize(t, out))

	size, err := saveStickerPNG(t.Context(), moving, out)
	require.NoError(t, err)
	require.Equal(t, image.Pt(64, 48), size)
	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, left, 1, "only the sticker is left")
}

// A page may claim any size and is drawn whole; at a fixed resolution this one would be
// too large to open.
func TestAnEnormousPDFPageIsDrawnSmall(t *testing.T) {
	needTools(t, "pdftoppm")
	useSendFolder(t)
	pdf := "%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj 2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj " +
		"3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 5000 5000]>>endobj\ntrailer<</Root 1 0 R>>\n"
	require.NotEmpty(t, generateDocumentThumbnail(t.Context(), []byte(pdf), "a.pdf", "application/pdf"))
}

func needTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " is not installed")
		}
	}
}

// Every picture goes through utils.OpenPicture, the one place with a limit.
func TestNothingElseOpensPictures(t *testing.T) {
	opens := regexp.MustCompile(`\b(imaging\.(Open|Decode)|(image|jpeg|png|webp|gif|bmp|tiff)\.Decode(All)?)\(`)
	found := map[string]int{}
	require.NoError(t, filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		code, err := os.ReadFile(path)
		if n := len(opens.FindAll(code, -1)); n > 0 {
			found[filepath.ToSlash(path)] = n
		}
		return err
	}))
	require.Equal(t, map[string]int{"../pkg/utils/wtf_picture.go": 1}, found)
}
