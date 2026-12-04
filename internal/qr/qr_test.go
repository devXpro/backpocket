package qr

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// wgConfig is a client config with throwaway keys, as a Deco would export it.
func wgConfig(t *testing.T) string {
	t.Helper()
	priv, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	peer, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	psk, err := wgtypes.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = 10.5.5.7/32\nDNS = 10.5.5.1\n\n[Peer]\nPublicKey = %s\nPresharedKey = %s\nAllowedIPs = 0.0.0.0/0\nEndpoint = home.example.net:51820\nPersistentKeepalive = 25\n", priv, peer.PublicKey(), psk)
}

// code renders text as a QR code with scale pixels per module and the
// standard quiet zone.
func code(t *testing.T, text string, scale int) *image.Gray {
	t.Helper()
	m, err := qrcode.NewQRCodeWriter().Encode(text, gozxing.BarcodeFormat_QR_CODE, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	img := image.NewGray(image.Rect(0, 0, m.GetWidth()*scale, m.GetHeight()*scale))
	for y := range img.Rect.Dy() {
		for x := range img.Rect.Dx() {
			v := uint8(255)
			if m.Get(x/scale, y/scale) {
				v = 0
			}
			img.Pix[y*img.Stride+x] = v
		}
	}
	return img
}

// photo puts the code, rotated and blurred, on a noisy uneven background of
// the given size: a rough stand-in for a phone photo of a screen.
func photo(code *image.Gray, w, h int, angle float64, seed uint64) *image.Gray {
	rng := rand.New(rand.NewPCG(seed, seed+1))
	img := image.NewGray(image.Rect(0, 0, w, h))
	sin, cos := math.Sincos(angle * math.Pi / 180)
	cw, ch := float64(code.Rect.Dx()), float64(code.Rect.Dy())
	cx, cy := float64(w)*0.45, float64(h)*0.55
	for y := range h {
		for x := range w {
			v := 150 + 60*float64(x)/float64(w) - 30*float64(y)/float64(h) // uneven light
			dx, dy := float64(x)-cx, float64(y)-cy
			u, w2 := cos*dx+sin*dy+cw/2, -sin*dx+cos*dy+ch/2 // inverse rotation
			if u >= 0 && w2 >= 0 && u < cw && w2 < ch {
				v = 40 + float64(code.GrayAt(int(u), int(w2)).Y)*0.75 // screen contrast
			}
			v += rng.NormFloat64() * 12
			img.Pix[y*img.Stride+x] = uint8(max(0, min(255, v)))
		}
	}
	blurred := image.NewGray(img.Rect)
	for y := 1; y < h-1; y++ {
		for x := 1; x < w-1; x++ {
			var s int
			for dy := -1; dy <= 1; dy++ {
				for dx := -1; dx <= 1; dx++ {
					s += int(img.Pix[(y+dy)*img.Stride+x+dx])
				}
			}
			blurred.Pix[y*blurred.Stride+x] = uint8(s / 9)
		}
	}
	return blurred
}

func encodeJPEG(t *testing.T, img image.Image, quality int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDecodeFindsTheConfig(t *testing.T) {
	conf := wgConfig(t)
	clean := code(t, conf, 6)
	inverted := image.NewGray(clean.Rect)
	for i, v := range clean.Pix {
		inverted.Pix[i] = 255 - v
	}
	transparent := image.NewNRGBA(clean.Rect) // black modules, see-through background
	for i, v := range clean.Pix {
		if v == 0 {
			transparent.Pix[4*i+3] = 255
		}
	}
	cases := map[string][]byte{
		"clean PNG":                 encodePNG(t, clean),
		"clean JPEG":                encodeJPEG(t, clean, 85),
		"one pixel per module":      encodePNG(t, code(t, conf, 1)),
		"inverted":                  encodePNG(t, inverted),
		"transparent background":    encodePNG(t, transparent),
		"photo 3000x2250, tilted 8": encodeJPEG(t, photo(code(t, conf, 7), 3000, 2250, 8, 1), 75),
		"photo 12 MP, tilted -5":    encodeJPEG(t, photo(code(t, conf, 11), 4032, 3024, -5, 2), 80),
		// About 7% of the frame width: only the fine copy reads it.
		"photo 12 MP, small code tilted 30": encodeJPEG(t, photo(code(t, conf, 5), 4032, 3024, 30, 5), 70),
	}
	for name, data := range cases {
		start := time.Now()
		got, err := Decode(data)
		if err != nil || got != conf {
			t.Errorf("%s: %v (text matches: %v)", name, err, got == conf)
			continue
		}
		t.Logf("%s: %d KiB decoded in %s", name, len(data)>>10, time.Since(start).Round(time.Millisecond))
	}
}

func TestDecodeRefusals(t *testing.T) {
	noise := image.NewGray(image.Rect(0, 0, 800, 600))
	rng := rand.New(rand.NewPCG(7, 8))
	for i := range noise.Pix {
		noise.Pix[i] = uint8(rng.IntN(256))
	}
	var gifData bytes.Buffer
	if err := gif.Encode(&gifData, code(t, "hello", 4), nil); err != nil {
		t.Fatal(err)
	}
	jpg := encodeJPEG(t, code(t, wgConfig(t), 4), 90)
	cases := []struct {
		name string
		data []byte
		want error
	}{
		{"no code", encodeJPEG(t, noise, 80), ErrNotFound},
		{"GIF", gifData.Bytes(), ErrUnsupported},
		{"HEIC", append([]byte{0, 0, 0, 0x18}, []byte("ftypheic\x00\x00\x00\x00mif1heic")...), ErrUnsupported},
		{"random bytes", []byte("definitely not an image"), ErrUnsupported},
		{"empty", nil, ErrUnsupported},
		{"truncated JPEG", jpg[:len(jpg)/2], ErrUnsupported},
		{"huge PNG header", pngHeader(t, 100_000, 100_000, 8, 2), ErrTooLarge},
		{"16-bit PNG of 30 MP", pngHeader(t, 6000, 5000, 16, 6), ErrTooLarge},
	}
	for _, c := range cases {
		if _, err := Decode(c.data); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

// pngHeader returns a PNG signature and an IHDR chunk claiming the given
// size: enough for DecodeConfig, nothing to decode.
func pngHeader(t *testing.T, w, h uint32, depth, colorType byte) []byte {
	t.Helper()
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = depth, colorType
	var b bytes.Buffer
	b.WriteString("\x89PNG\r\n\x1a\n")
	_ = binary.Write(&b, binary.BigEndian, uint32(len(ihdr)))
	chunk := append([]byte("IHDR"), ihdr...)
	b.Write(chunk)
	_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(chunk))
	if _, _, err := image.DecodeConfig(bytes.NewReader(b.Bytes())); err != nil {
		t.Fatalf("crafted header does not parse: %v", err)
	}
	return b.Bytes()
}

func TestDecodeReturnsAnyText(t *testing.T) {
	// The caller decides whether the text is a WireGuard config.
	got, err := Decode(encodePNG(t, code(t, "https://example.com/", 5)))
	if err != nil || got != "https://example.com/" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestBytesPerPixel(t *testing.T) {
	if bytesPerPixel(color.GrayModel) != 1 || bytesPerPixel(color.YCbCrModel) != 3 || bytesPerPixel(color.NRGBA64Model) != 8 || bytesPerPixel(color.Palette{color.Black}) != 1 {
		t.Error("bytesPerPixel")
	}
}
