// Package qr finds a QR code in a JPEG or PNG image and returns its text. It
// is pure Go (github.com/makiuchi-d/gozxing, MIT), so the web page needs no
// browser feature beyond a file input.
//
// Phone photos are large (12 to 48 MP) and the router's CPU is small, so the
// image is first turned into a grey copy of at most fineSide pixels, and a
// few scales are tried, the small ones first: they are cheap, and shrinking
// also smooths out the moire of a photographed screen. The fine copy comes
// last, for codes that fill only a small part of the photo. HEIC and every
// format other than JPEG and PNG are refused.
package qr

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	_ "image/jpeg" // the JPEG decoder
	_ "image/png"  // the PNG decoder

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
)

// Errors of Decode.
var (
	ErrUnsupported = errors.New("not a readable JPEG or PNG image")
	ErrTooLarge    = errors.New("image has too many pixels")
	ErrNotFound    = errors.New("no readable QR code in the image")
)

const (
	maxPixels  = 50_000_000 // a 48 MP phone photo fits
	maxDecoded = 200 << 20  // bytes the decoded image may need
	fineSide   = 4100       // longest side of the grey copy (a 12 MP photo stays whole)
	minSide    = 600        // smaller images are enlarged to about this size
)

// Decode returns the text of the first QR code found in a JPEG or PNG image.
// It checks the image's header before decoding it, so a small file that
// claims huge dimensions is refused without allocating its pixels.
func Decode(data []byte) (string, error) {
	fine, err := load(data)
	if err != nil {
		return "", err
	}
	if long := max(fine.w, fine.h); long < minSide {
		fine = fine.enlarge((minSide + long - 1) / long)
	}
	base := fine.shrinkTo(2000)
	small := base.shrinkTo(1200)
	tries := []attempt{
		{g: small},
		{g: base},
		{g: base.shrinkTo(800)},
		{g: small, invert: true}, // light modules on a dark background
		{g: base, pure: true},    // a clean image of the code alone
		{g: fine},                // a code that fills a small part of the photo
	}
	for i, t := range tries {
		if seen(tries[:i], t) {
			continue
		}
		if text, ok := find(t); ok {
			return text, nil
		}
	}
	return "", ErrNotFound
}

type attempt struct {
	g            *gray
	invert, pure bool
}

func seen(done []attempt, t attempt) bool {
	for _, d := range done {
		if d == t {
			return true
		}
	}
	return false
}

// gray is an 8-bit luminance picture, row by row.
type gray struct {
	pix  []byte
	w, h int
}

// load decodes the image into a grey copy of at most fineSide pixels. The
// full-size image is garbage as soon as load returns.
func load(data []byte) (*gray, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png") || cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, ErrUnsupported
	}
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if pixels > maxPixels || pixels*bytesPerPixel(cfg.ColorModel) > maxDecoded {
		return nil, ErrTooLarge
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, ErrUnsupported
	}
	b := img.Bounds()
	return grayOf(img, (max(b.Dx(), b.Dy())+fineSide-1)/fineSide), nil
}

// bytesPerPixel is the worst case for an image of this colour model.
func bytesPerPixel(m color.Model) int64 {
	switch m {
	case color.GrayModel:
		return 1
	case color.Gray16Model:
		return 2
	case color.YCbCrModel:
		return 3 // 4:4:4; subsampled JPEGs need less
	case color.CMYKModel, color.RGBAModel, color.NRGBAModel:
		return 4
	}
	if _, ok := m.(color.Palette); ok {
		return 1
	}
	return 8 // 16-bit colour
}

// grayOf averages k×k blocks of img into a grey picture.
func grayOf(img image.Image, k int) *gray {
	b := img.Bounds()
	k = max(k, 1)
	w, h := b.Dx()/k, b.Dy()/k
	if w < 1 || h < 1 {
		k, w, h = 1, b.Dx(), b.Dy()
	}
	lum := lumaFunc(img)
	g := &gray{pix: make([]byte, w*h), w: w, h: h}
	for y := range h {
		for x := range w {
			var sum uint32
			for dy := range k {
				for dx := range k {
					sum += lum(b.Min.X+x*k+dx, b.Min.Y+y*k+dy)
				}
			}
			g.pix[y*w+x] = byte(sum / uint32(k*k))
		}
	}
	return g
}

// lumaFunc returns the luminance (0..255) of a pixel, transparent parts taken
// as white. JPEG photos (YCbCr) use the Y plane directly.
func lumaFunc(img image.Image) func(x, y int) uint32 {
	switch m := img.(type) {
	case *image.YCbCr:
		return func(x, y int) uint32 { return uint32(m.Y[m.YOffset(x, y)]) }
	case *image.Gray:
		return func(x, y int) uint32 { return uint32(m.Pix[m.PixOffset(x, y)]) }
	case *image.NRGBA:
		return func(x, y int) uint32 {
			p := m.Pix[m.PixOffset(x, y):]
			l, a := (uint32(p[0])+2*uint32(p[1])+uint32(p[2]))/4, uint32(p[3])
			return (l*a + 255*(255-a)) / 255
		}
	case *image.RGBA: // premultiplied: every channel is at most alpha
		return func(x, y int) uint32 {
			p := m.Pix[m.PixOffset(x, y):]
			return (uint32(p[0])+2*uint32(p[1])+uint32(p[2]))/4 + 255 - uint32(p[3])
		}
	}
	return func(x, y int) uint32 {
		r, g, b, a := img.At(x, y).RGBA() // premultiplied, 16 bits
		return ((r+2*g+b)/4 + 0xffff - a) >> 8
	}
}

// shrinkTo averages the picture down to a longest side of about side.
func (g *gray) shrinkTo(side int) *gray {
	k := (max(g.w, g.h) + side/2) / side
	if k <= 1 {
		return g
	}
	w, h := g.w/k, g.h/k
	out := &gray{pix: make([]byte, w*h), w: w, h: h}
	for y := range h {
		for x := range w {
			var sum int
			for dy := range k {
				row := (y*k + dy) * g.w
				for dx := range k {
					sum += int(g.pix[row+x*k+dx])
				}
			}
			out.pix[y*w+x] = byte(sum / (k * k))
		}
	}
	return out
}

// enlarge scales the picture up k times (nearest neighbour), for codes
// rendered with one or two pixels per module.
func (g *gray) enlarge(k int) *gray {
	out := &gray{pix: make([]byte, g.w*k*g.h*k), w: g.w * k, h: g.h * k}
	for y := range out.h {
		for x := range out.w {
			out.pix[y*out.w+x] = g.pix[(y/k)*g.w+x/k]
		}
	}
	return out
}

// find runs the decoder once. A panic inside the decoder (a bug triggered by
// odd input) counts as "not found" instead of taking the daemon down.
func find(t attempt) (text string, ok bool) {
	defer func() {
		if recover() != nil {
			text, ok = "", false
		}
	}()
	pix := t.g.pix
	if t.invert {
		pix = make([]byte, len(t.g.pix))
		for i, v := range t.g.pix {
			pix[i] = 255 - v
		}
	}
	src, err := gozxing.NewPlanarYUVLuminanceSource(pix, t.g.w, t.g.h, 0, 0, t.g.w, t.g.h, false)
	if err != nil {
		return "", false
	}
	bmp, err := gozxing.NewBinaryBitmap(gozxing.NewHybridBinarizer(src))
	if err != nil {
		return "", false
	}
	hints := map[gozxing.DecodeHintType]interface{}{
		gozxing.DecodeHintType_TRY_HARDER:    true,
		gozxing.DecodeHintType_CHARACTER_SET: "UTF-8",
	}
	if t.pure {
		hints[gozxing.DecodeHintType_PURE_BARCODE] = true
	}
	res, err := qrcode.NewQRCodeReader().Decode(bmp, hints)
	if err != nil {
		return "", false
	}
	return res.GetText(), true
}
