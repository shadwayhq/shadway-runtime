package protecteddata

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

// solidPNG builds a w by h image filled with one color, encoded as PNG. It gives
// the sanitizer tests a real image to mask.
func solidPNG(t *testing.T, w, h int, c color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode fixture png: %v", err)
	}
	return buf.Bytes()
}

func decodePNG(t *testing.T, b []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("decode png: %v", err)
	}
	return img
}

func TestSanitize_PaintsMaskBlack(t *testing.T) {
	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	raw := solidPNG(t, 10, 10, white)

	got, err := Sanitize(raw, []Rect{{X: 2, Y: 2, W: 3, H: 3}})
	if err != nil {
		t.Fatalf("Sanitize: %v", err)
	}

	img := decodePNG(t, got.PNG())
	// A pixel inside the mask must be opaque black.
	r, g, b, a := img.At(3, 3).RGBA()
	if r != 0 || g != 0 || b != 0 || a>>8 != 255 {
		t.Fatalf("masked pixel = (%d,%d,%d,%d), want opaque black", r>>8, g>>8, b>>8, a>>8)
	}
	// A pixel outside the mask must be untouched white.
	r, g, b, _ = img.At(8, 8).RGBA()
	if r>>8 != 255 || g>>8 != 255 || b>>8 != 255 {
		t.Fatalf("unmasked pixel = (%d,%d,%d), want white", r>>8, g>>8, b>>8)
	}
}

func TestSanitize_RejectsUndecodableImage(t *testing.T) {
	if _, err := Sanitize([]byte("not a png"), nil); err == nil {
		t.Fatal("Sanitize on garbage bytes: got nil err, want failure")
	}
}

func TestSanitize_RejectsMaskOutsideBounds(t *testing.T) {
	raw := solidPNG(t, 4, 4, color.RGBA{A: 255})
	if _, err := Sanitize(raw, []Rect{{X: 100, Y: 100, W: 5, H: 5}}); err == nil {
		t.Fatal("Sanitize with out-of-bounds mask: got nil err, want failure")
	}
}

// A no-mask call still returns a valid, decodable SanitizedImage, so "is a
// SanitizedImage" always means "went through the sanitizer".
func TestSanitize_NoMasksStillReencodes(t *testing.T) {
	raw := solidPNG(t, 4, 4, color.RGBA{A: 255})
	got, err := Sanitize(raw, nil)
	if err != nil {
		t.Fatalf("Sanitize with no masks: %v", err)
	}
	if len(got.PNG()) == 0 {
		t.Fatal("SanitizedImage has empty PNG")
	}
	decodePNG(t, got.PNG())
}
