package render

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"

	"github.com/sl4wa/loe-schedule-go-api/resources"
)

// parsedFonts parses the embedded fonts once per process; faces are made
// from them per image, as a face is not safe for concurrent use.
var parsedFonts = sync.OnceValues(func() (map[string]*opentype.Font, error) {
	fonts := make(map[string]*opentype.Font)
	for _, name := range []string{"Inter-Bold", "Inter-SemiBold"} {
		data, err := resources.FS.ReadFile("fonts/" + name + ".ttf")
		if err != nil {
			return nil, err
		}
		f, err := opentype.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		fonts[name] = f
	}
	return fonts, nil
})

// face is a font at one pixel size with the metrics the layout uses.
type face struct {
	font.Face
	size      int
	capHeight int // height of a capital letter above the baseline
	digit     fixed.Int26_6
}

func newFace(fontName string, size int) (*face, error) {
	fonts, err := parsedFonts()
	if err != nil {
		return nil, err
	}
	ff, err := opentype.NewFace(fonts[fontName], &opentype.FaceOptions{
		Size: float64(size), DPI: 72, Hinting: font.HintingNone,
	})
	if err != nil {
		return nil, fmt.Errorf("%s %dpx: %w", fontName, size, err)
	}
	f := &face{Face: ff, size: size}
	if b, _, ok := ff.GlyphBounds('H'); ok {
		f.capHeight = (-b.Min.Y).Ceil()
	}
	for r := '0'; r <= '9'; r++ {
		if adv, ok := ff.GlyphAdvance(r); ok {
			f.digit = max(f.digit, adv)
		}
	}
	return f, nil
}

func (f *face) glyph(r rune) rune {
	if _, ok := f.GlyphAdvance(r); ok {
		return r
	}
	return '?'
}

// layout walks the text, calling fn with each glyph's pen position, and
// returns the total advance. With tabular set, digits share one advance
// so columns of times line up.
func (f *face) layout(s string, tabular bool, fn func(r rune, pen fixed.Int26_6)) fixed.Int26_6 {
	var pen fixed.Int26_6
	for _, r := range s {
		r = f.glyph(r)
		adv, _ := f.GlyphAdvance(r)
		origin := pen
		if tabular && r >= '0' && r <= '9' {
			origin += (f.digit - adv) / 2
			adv = f.digit
		}
		if fn != nil {
			fn(r, origin)
		}
		pen += adv
	}
	return pen
}

// width returns the text's width in pixels.
func (f *face) width(s string, tabular bool) int {
	return f.layout(s, tabular, nil).Round()
}

// draw draws s with its baseline starting at (x, y).
func (f *face) draw(dst draw.Image, x, y int, s string, c color.Color, tabular bool) {
	src := image.NewUniform(c)
	f.layout(s, tabular, func(r rune, pen fixed.Int26_6) {
		dot := fixed.Point26_6{X: fixed.I(x) + fixed.I(pen.Round()), Y: fixed.I(y)}
		dr, mask, maskp, _, ok := f.Glyph(dot, r)
		if ok {
			draw.DrawMask(dst, dr, src, image.Point{}, mask, maskp, draw.Over)
		}
	})
}
