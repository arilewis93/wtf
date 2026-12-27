package utils

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math"
	"runtime/debug"

	pkgError "github.com/aldinokemal/go-whatsapp-web-multidevice/pkg/error"
	"github.com/disintegration/imaging"
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	"golang.org/x/sync/semaphore"
)

// pictureBudget is the memory all open pictures may take together, on a server
// with 512 MB. A 48 megapixel phone photo sent in HD takes 338 MB of it. What
// does not fit beside the pictures already open waits for them; what could
// never fit is refused.
const pictureBudget = 384 << 20

// bigPicture is the size from which a picture's memory is handed back at once,
// so that the next one does not come on top of it.
const bigPicture = 32 << 20

var pictureShares = semaphore.NewWeighted(pictureBudget)

// PicturePlan is what will be made of a picture, which is held in memory with it.
type PicturePlan struct {
	Widths []int // resized to each of these widths, keeping its shape
	Fit    int   // made to fit a square of this size
	Square bool  // cut to a square
	Turn   bool  // turned the way the camera was held
}

// OpenPicture is the one place that opens a picture somebody sent. The picture
// may only be used inside use.
func OpenPicture(ctx context.Context, data []byte, plan PicturePlan, use func(image.Image) error) error {
	return ReservePicture(ctx, data, plan, func() error {
		img, err := imaging.Decode(bytes.NewReader(data), imaging.AutoOrientation(plan.Turn))
		if err != nil {
			return err
		}
		return use(img)
	})
}

// ReservePicture does work, which opens the picture in data, once there is
// memory for it. A few bytes can claim any size, so what it takes is worked
// out from its first bytes, before anything is opened.
func ReservePicture(ctx context.Context, data []byte, plan PicturePlan, work func() error) error {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return err
	}
	cost := pictureCost(data, cfg, format, plan)
	if cost > pictureBudget {
		return pkgError.ValidationError(fmt.Sprintf("the picture is too large to open: %d x %d. Send a smaller one", cfg.Width, cfg.Height))
	}
	return withPictureBudget(ctx, cost, work)
}

func withPictureBudget(ctx context.Context, cost int64, work func() error) error {
	if err := pictureShares.Acquire(ctx, cost); err != nil {
		return err
	}
	defer func() {
		if cost >= bigPicture {
			debug.FreeOSMemory()
		}
		pictureShares.Release(cost)
	}()
	return work()
}

// pictureCost is the most memory, in bytes, that opening a picture and carrying
// out plan takes. The rates are what each decoder allocates for one pixel.
func pictureCost(data []byte, cfg image.Config, format string, plan PicturePlan) int64 {
	w, h := float64(cfg.Width), float64(cfg.Height)
	var rate float64
	switch format {
	case "jpeg":
		rate = jpegRate(data)
		w, h = math.Ceil(w/32)*32, math.Ceil(h/32)*32 // whole blocks
		if plan.Turn {
			rate += 4
		}
	case "png":
		rate = 4
		if len(data) > 28 && data[24] == 16 { // bits for each colour
			rate = 8
		}
		if len(data) > 28 && data[28] != 0 { // sent in passes, put together after
			rate *= 2
		}
	case "gif":
		rate = 2
	case "bmp":
		rate = 4
	case "webp":
		rate = 2
		if cfg.ColorModel != color.YCbCrModel || bytes.Contains(data, []byte("VP8L")) {
			rate = 10 // lossless, or see-through, which is stored lossless
		}
	default: // tiff: a strip is read whole, by doubling, beside the picture
		rate = 32
	}
	cost := w*h*rate + float64(len(data))

	long, short := max(w, h), min(w, h)
	for _, width := range plan.Widths {
		// Made narrow first and then short; a tall sliver grows instead.
		cost += 4 * float64(width) * (h + float64(width)*h/w)
	}
	if plan.Fit > 0 {
		fit := float64(plan.Fit)
		cost += 4 * (min(fit, w)*long + min(fit, w)*min(fit, h))
	}
	if plan.Square {
		cost += 4 * short * short
	}
	return int64(min(cost, math.MaxInt64/2))
}

// jpegRate is what a JPEG takes for one pixel: one byte for each colour sample,
// four more when it is progressive, and four when it is unpacked to RGB. It
// finds the frame header exactly as image/jpeg does, so that nothing placed
// before it is taken for one.
func jpegRate(data []byte) float64 {
	const worst = 24 // four full colours, progressive, unpacked
	for p := 2; p+4 <= len(data); {
		if data[p] != 0xff {
			p++
			continue
		}
		marker := data[p+1]
		if marker == 0 {
			p += 2
			continue
		}
		for p += 2; marker == 0xff && p < len(data); p++ {
			marker = data[p]
		}
		if marker >= 0xd0 && marker <= 0xd7 {
			continue
		}
		if p+2 > len(data) {
			break
		}
		segment := data[p+2:]
		p += int(binary.BigEndian.Uint16(data[p:]))
		if marker < 0xc0 || marker > 0xc2 {
			continue
		}
		if len(segment) < 6 || len(segment) < 6+3*int(segment[5]) {
			break
		}
		colours := int(segment[5])
		samples, most := 0, 1
		var names []byte
		for i := range colours {
			hv := segment[7+3*i]
			area := int(hv>>4) * int(hv&15)
			samples, most = samples+area, max(most, area)
			names = append(names, segment[6+3*i])
		}
		rate := float64(samples) / float64(most)
		if marker == 0xc2 {
			rate *= 5
		}
		if colours == 4 || string(names) == "RGB" || saysPlainRGB(data) {
			rate += 4
		}
		return rate
	}
	return worst
}

// saysPlainRGB reports whether an Adobe note, wherever it is, says that the
// colours are stored as they are.
func saysPlainRGB(data []byte) bool {
	note := []byte("Adobe")
	for at := 0; ; at += len(note) {
		next := bytes.Index(data[at:], note)
		if next < 0 {
			return false
		}
		at += next
		if at >= 4 && data[at-4] == 0xff && data[at-3] == 0xee && at+11 < len(data) && data[at+11] == 0 {
			return true
		}
	}
}
