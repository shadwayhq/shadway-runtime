package protecteddata

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"slices"
)

// Rect is an image region in pixels that must be painted over before the image
// is shown to the model. The browser layer computes these from a DOM snapshot
// around a protected field. This package only applies them.
type Rect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// SanitizedImage is a PNG that has passed through [Sanitize]. The firewall
// admits only this image form into a model request once a browser run has
// materialized a protected value. A raw screenshot cannot prove its protected
// regions were masked. A SanitizedImage can, because the only way to get one is
// to call Sanitize, which paints over every masked region.
//
// The fields are unexported, so no other package can build a SanitizedImage from
// arbitrary bytes with a struct literal. That is the point: holding a
// SanitizedImage proves the masking ran.
type SanitizedImage struct {
	png   []byte
	masks []Rect
}

// Sanitize decodes a PNG, paints every masked region solid black, and returns
// the re-encoded result. It is the only constructor of [SanitizedImage]. A
// caller with no regions to hide still calls it, so "is a SanitizedImage" and
// "went through the sanitizer" mean the same thing.
//
// It fails closed. An image that will not decode, or a mask that does not touch
// the image bounds, returns an error instead of an unmasked image.
func Sanitize(rawPNG []byte, masks []Rect) (SanitizedImage, error) {
	src, err := png.Decode(bytes.NewReader(rawPNG))
	if err != nil {
		return SanitizedImage{}, fmt.Errorf("protecteddata: decode image to sanitize: %w", err)
	}

	bounds := src.Bounds()
	canvas := image.NewRGBA(bounds)
	draw.Draw(canvas, bounds, src, bounds.Min, draw.Src)

	black := image.NewUniform(color.RGBA{A: 255})
	for _, m := range masks {
		region := image.Rect(m.X, m.Y, m.X+m.W, m.Y+m.H).Intersect(bounds)
		if region.Empty() {
			return SanitizedImage{}, fmt.Errorf("protecteddata: mask %+v falls outside image bounds %v", m, bounds)
		}
		draw.Draw(canvas, region, black, image.Point{}, draw.Src)
	}

	var out bytes.Buffer
	if err := png.Encode(&out, canvas); err != nil {
		return SanitizedImage{}, fmt.Errorf("protecteddata: re-encode sanitized image: %w", err)
	}
	return SanitizedImage{png: out.Bytes(), masks: slices.Clone(masks)}, nil
}

// PNG returns the sanitized image bytes for a model request. The slice is the
// re-encoded output. Treat it as read-only.
func (s SanitizedImage) PNG() []byte { return s.png }

// Masks returns a copy of the regions that were painted over, for the audit
// trail. Callers never mutate the sanitizer's record.
func (s SanitizedImage) Masks() []Rect { return slices.Clone(s.masks) }
