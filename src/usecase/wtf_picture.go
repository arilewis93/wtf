package usecase

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"time"

	"github.com/aldinokemal/go-whatsapp-web-multidevice/config"
	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/utils"
	"github.com/disintegration/imaging"
	"github.com/sirupsen/logrus"
)

const (
	thumbnailWidth  = 100
	compressedWidth = 600
	stickerMaxEdge  = 512
	avatarMaxEdge   = 640
)

// pictureError keeps a refusal as it is, a 400 with its reason, and makes
// anything else the server error message describes.
func pictureError(err error, message string) error {
	var refused pkgError.ValidationError
	if errors.As(err, &refused) {
		return refused
	}
	return pkgError.InternalServerError(message)
}

func openPictureFile(ctx context.Context, path string, plan utils.PicturePlan, use func(image.Image) error) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return utils.OpenPicture(ctx, data, plan, use)
}

type imageFiles struct {
	image, thumbnail string   // what is sent
	files            []string // what was written, to be deleted after
}

// prepareImageFiles writes the thumbnail of the picture at original and, when
// it is to be compressed or sent in HD, the picture itself.
func prepareImageFiles(ctx context.Context, original, imageName string, compress, hd bool) (made imageFiles, err error) {
	plan := utils.PicturePlan{Widths: []int{thumbnailWidth}, Turn: hd}
	switch {
	case hd:
		plan.Fit = hdImageMaxEdge
	case compress:
		plan.Widths = append(plan.Widths, compressedWidth)
	}
	made.image = original
	opened := false
	err = openPictureFile(ctx, original, plan, func(src image.Image) error {
		opened = true
		made.thumbnail = fmt.Sprintf("%s/thumbnails-%s", config.PathSendItems, imageName)
		made.files = append(made.files, made.thumbnail)
		if err := imaging.Save(imaging.Resize(src, thumbnailWidth, 0, imaging.Lanczos), made.thumbnail); err != nil {
			return pkgError.InternalServerError(fmt.Sprintf("failed to save thumbnail %v", err))
		}
		prepared, processed := prepareImageForSend(src, compress, hd)
		if !processed {
			return nil
		}
		path, err := saveProcessedImage(prepared, config.PathSendItems, imageName, hd)
		made.files = append(made.files, path)
		if err != nil {
			return pkgError.InternalServerError(fmt.Sprintf("failed to save processed image %v", err))
		}
		made.image = path
		return nil
	})
	if err != nil && !opened {
		err = pictureError(err, fmt.Sprintf("Failed to open image file '%s' for thumbnail generation: %v. Possible causes: file not found, unsupported format, or permission denied.", original, err))
	}
	return made, err
}

func saveWebPAsPNG(ctx context.Context, webp []byte, path string) error {
	return utils.OpenPicture(ctx, webp, utils.PicturePlan{}, func(img image.Image) error {
		return imaging.Save(img, path)
	})
}

func savePictureThumbnail(ctx context.Context, picture, thumbnail string) error {
	return openPictureFile(ctx, picture, utils.PicturePlan{Widths: []int{thumbnailWidth}}, func(img image.Image) error {
		return imaging.Save(imaging.Resize(img, thumbnailWidth, 0, imaging.Lanczos), thumbnail)
	})
}

// saveStickerPNG writes the picture at path as a PNG no larger than a sticker.
func saveStickerPNG(ctx context.Context, path, pngPath string) (size image.Point, err error) {
	resize := func(img image.Image) error {
		width, height := img.Bounds().Dx(), img.Bounds().Dy()
		if width > stickerMaxEdge || height > stickerMaxEdge {
			if width > height {
				img = imaging.Resize(img, stickerMaxEdge, 0, imaging.Lanczos)
			} else {
				img = imaging.Resize(img, 0, stickerMaxEdge, imaging.Lanczos)
			}
		}
		if err := imaging.Save(img, pngPath); err != nil {
			return pkgError.InternalServerError(fmt.Sprintf("failed to save temporary PNG: %v", err))
		}
		size = img.Bounds().Size()
		return nil
	}
	plan := utils.PicturePlan{Fit: stickerMaxEdge}

	err = openPictureFile(ctx, path, plan, resize)
	var refused pkgError.ValidationError
	var failed pkgError.InternalServerError
	if err == nil || errors.As(err, &refused) || errors.As(err, &failed) {
		return size, err
	}

	// An animated webp cannot be opened here: take its first frame.
	logrus.Warnf("cannot open the sticker %s: %v. Trying its first frame...", path, err)
	frame := pngPath + ".frame.png"
	defer func() { _ = os.Remove(frame) }()
	if frameErr := saveFirstWebPFrame(ctx, path, frame); frameErr != nil {
		return size, pictureError(frameErr, fmt.Sprintf("failed to open image for sticker conversion: %v (animated WebP requires webpmux and dwebp tools: %v)", err, frameErr))
	}
	if err := openPictureFile(ctx, frame, plan, resize); err != nil {
		return size, pictureError(err, fmt.Sprintf("failed to open fallback PNG image: %v", err))
	}
	return size, nil
}

func saveFirstWebPFrame(ctx context.Context, webp, pngPath string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	frame := pngPath + ".webp"
	defer func() { _ = os.Remove(frame) }()
	if output, err := mediaCommand(ctx, "webpmux", "-get", "frame", "1", webp, "-o", frame).CombinedOutput(); err != nil {
		return fmt.Errorf("webpmux: %w: %s", err, output)
	}
	data, err := os.ReadFile(frame)
	if err != nil {
		return err
	}
	return utils.ReservePicture(ctx, data, utils.PicturePlan{}, func() error {
		if output, err := mediaCommand(ctx, "dwebp", frame, "-o", pngPath).CombinedOutput(); err != nil {
			return fmt.Errorf("dwebp: %w: %s", err, output)
		}
		return nil
	})
}

// squareAvatar cuts the middle out of a picture, as large as an avatar may be.
func squareAvatar(ctx context.Context, picture io.Reader) ([]byte, error) {
	data, err := io.ReadAll(picture)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	err = utils.OpenPicture(ctx, data, utils.PicturePlan{}, func(src image.Image) error {
		width, height := src.Bounds().Dx(), src.Bounds().Dy()
		size := min(width, height, avatarMaxEdge)
		left, top := (width-size)/2, (height-size)/2
		cropped := imaging.Crop(src, image.Rect(left, top, left+size, top+size))
		return imaging.Encode(&out, cropped, imaging.JPEG, imaging.JPEGQuality(80))
	})
	if err != nil {
		return nil, pictureError(err, fmt.Sprintf("failed to decode image: %v", err))
	}
	return out.Bytes(), nil
}
