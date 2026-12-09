// Package render draws a day's schedule as a PNG: a square image with a
// card per group, or a wide image for a single group. Images are built and
// encoded in memory.
package render

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"time"

	"golang.org/x/image/vector"

	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
	"github.com/sl4wa/loe-schedule-go-api/internal/text"
)

// Every day image is the same 1080 square: Telegram shows a photo up to
// about square at the full chat width and shrinks taller ones. The grid
// keeps at least four rows of three cards; only the time text steps down on
// days when a group has many outages.
const (
	imageSize       = 1080
	margin          = 40
	top             = 40
	headerToContent = 26
	bottom          = 36
	gap             = 16
	columns         = 3
	minRows         = 4
	cardPad         = 22
	cardPadCompact  = 14
	cardRadius      = 24
	labelBarGap     = 18
	barHeight       = 18
	barRadius       = 4

	// The single-group image: one card as wide as the image, as tall as its
	// outage times need.
	groupPad       = 32
	groupBarHeight = 28
	groupBarRadius = 6
	groupHourGap   = 12
	groupColumns   = 3

	minutesPerDay = 24 * 60
)

var (
	colorPage  = rgb(0xF1F3F5)
	colorCard  = rgb(0xFFFFFF)
	colorText  = rgb(0x111827)
	colorMuted = rgb(0x6B7280)
	colorTrack = rgb(0xE5E7EB)
	colorTick  = rgb(0xC9CDD3)
	colorOff   = rgb(0xF59E0B)
	colorOn    = rgb(0x16A34A)
)

func rgb(v uint32) color.RGBA {
	return color.RGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 0xFF}
}

// timeSizes are the time text sizes, largest first.
var timeSizes = []int{36, 33, 30, 27, 24, 21, 18}

// ErrDoesNotFit is returned when a group has more outages than a card can
// show even with the smallest text.
var ErrDoesNotFit = errors.New("outages do not fit a card")

// Header is what the top of both images shows: the day and when the
// provider last updated the schedule.
type Header struct {
	Date    schedule.Date
	Today   schedule.Date
	Updated time.Time
}

// heading is "Сьогодні, 13.02", "Завтра, 14.02" or "15.02.2026".
func (h Header) heading() string {
	switch h.Date {
	case h.Today:
		return text.Message("schedule.image.today", h.Date.Short())
	case h.Today.AddDays(1):
		return text.Message("schedule.image.tomorrow", h.Date.Short())
	}
	return h.Date.Provider()
}

// updated is "станом на 07:20" for a stamp from today, "станом на 19:05
// 12.02" otherwise.
func (h Header) updated() string {
	stamp := h.Updated.Format("15:04")
	if schedule.DateOf(h.Updated) != h.Today {
		stamp += " " + schedule.DateOf(h.Updated).Short()
	}
	return text.Message("schedule.image.updated", stamp)
}

// faces are the text styles of one image.
type faces struct {
	title, group, note, time *face
	timeStep                 int // baseline to baseline between time lines
	pad                      int // card padding, also label to times
}

func baseFaces() (*faces, error) {
	var f faces
	var err error
	if f.title, err = newFace("Inter-Bold", 56); err != nil {
		return nil, err
	}
	if f.group, err = newFace("Inter-Bold", 44); err != nil {
		return nil, err
	}
	if f.note, err = newFace("Inter-SemiBold", 30); err != nil {
		return nil, err
	}
	return &f, nil
}

func (f *faces) setTime(size int) error {
	t, err := newFace("Inter-SemiBold", size)
	if err != nil {
		return err
	}
	f.time, f.timeStep = t, size*5/4
	return nil
}

func (f *faces) headerBottom() int {
	return top + f.note.capHeight + 16 + f.title.capHeight + headerToContent
}

// drawHeader draws the muted title over the date heading, with the "as of"
// stamp on the right.
func drawHeader(img *image.RGBA, f *faces, h Header) {
	overline := top + f.note.capHeight
	baseline := overline + 16 + f.title.capHeight
	updated := h.updated()
	f.note.draw(img, margin, overline, text.Message("schedule.image.title"), colorMuted, false)
	f.title.draw(img, margin, baseline, h.heading(), colorText, false)
	f.note.draw(img, img.Bounds().Dx()-margin-f.note.width(updated, true), baseline, updated, colorMuted, true)
}

func newCanvas(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(colorPage), image.Point{}, draw.Src)
	return img
}

func encode(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("encode png: %w", err)
	}
	return buf.Bytes(), nil
}

// roundRect fills an antialiased rectangle with corners of radius r, its
// pixels taken from src (aligned with the rectangle's top-left corner).
//
// The shape goes through an alpha mask and draw.DrawMask, which have fast
// paths for these image types; rasterizing src directly allocates per pixel.
func roundRect(dst draw.Image, rect image.Rectangle, r int, src image.Image) {
	w, h := float32(rect.Dx()), float32(rect.Dy())
	rr := min(float32(r), w/2, h/2)
	const k = 0.5523 // control point distance for a quarter circle
	z := vector.NewRasterizer(rect.Dx(), rect.Dy())
	z.MoveTo(rr, 0)
	z.LineTo(w-rr, 0)
	z.CubeTo(w-rr+k*rr, 0, w, rr-k*rr, w, rr)
	z.LineTo(w, h-rr)
	z.CubeTo(w, h-rr+k*rr, w-rr+k*rr, h, w-rr, h)
	z.LineTo(rr, h)
	z.CubeTo(rr-k*rr, h, 0, h-rr+k*rr, 0, h-rr)
	z.LineTo(0, rr)
	z.CubeTo(0, rr-k*rr, rr-k*rr, 0, rr, 0)
	z.ClosePath()

	mask := image.NewAlpha(image.Rect(0, 0, rect.Dx(), rect.Dy()))
	z.Draw(mask, mask.Bounds(), image.Opaque, image.Point{})
	draw.DrawMask(dst, rect, src, image.Point{}, mask, image.Point{}, draw.Over)
}

func inOutage(g schedule.Group, minute int) bool {
	for _, r := range g.Ranges {
		if minute >= r.Start && minute < r.End {
			return true
		}
	}
	return false
}

// drawBar draws a 24-hour bar: outages in the accent color on a grey track,
// with faint ticks at 06, 12 and 18 where the power is on.
func drawBar(dst draw.Image, g schedule.Group, rect image.Rectangle, r int) {
	w := rect.Dx()
	cols := make([]color.RGBA, w)
	for x := range cols {
		minute := (x*2 + 1) * minutesPerDay / (2 * w)
		cols[x] = colorTrack
		if inOutage(g, minute) {
			cols[x] = colorOff
		}
	}
	for tick := 1; tick < 4; tick++ {
		x := w * tick / 4
		if x >= 1 && cols[x] == colorTrack && cols[x-1] == colorTrack {
			cols[x], cols[x-1] = colorTick, colorTick
		}
	}
	// One row of colors, repeated down the bar.
	src := image.NewRGBA(image.Rect(0, 0, w, rect.Dy()))
	row := src.Pix[:4*w]
	for x, c := range cols {
		copy(row[4*x:], []uint8{c.R, c.G, c.B, c.A})
	}
	for y := 1; y < rect.Dy(); y++ {
		copy(src.Pix[y*src.Stride:], row)
	}
	roundRect(dst, rect, r, src)
}

func rangeText(r schedule.Range) string {
	return fmt.Sprintf("%02d:%02d–%02d:%02d", r.Start/60, r.Start%60, r.End/60, r.End%60)
}

func timeLines(g schedule.Group) int {
	return max(len(g.Ranges), 1)
}

func (f *faces) cardHeight(lines int) int {
	return f.pad + f.group.capHeight + f.pad + f.time.capHeight + (lines-1)*f.timeStep + f.pad
}

// fitTime picks the largest time text that fits lines time ranges in a card
// of the given height, tightening the padding before the text shrinks.
func (f *faces) fitTime(lines, height int) error {
	for _, size := range timeSizes {
		if err := f.setTime(size); err != nil {
			return err
		}
		for _, pad := range []int{cardPad, cardPadCompact} {
			if f.pad = pad; f.cardHeight(lines) <= height {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: %d outages", ErrDoesNotFit, lines)
}

func drawCard(img *image.RGBA, f *faces, g schedule.Group, card image.Rectangle, labelWidth int) {
	roundRect(img, card, cardRadius, image.NewUniform(colorCard))
	baseline := card.Min.Y + f.pad + f.group.capHeight
	f.group.draw(img, card.Min.X+f.pad, baseline, g.Name, colorText, false)
	barX := card.Min.X + f.pad + labelWidth + labelBarGap
	barY := baseline - f.group.capHeight/2 - barHeight/2
	drawBar(img, g, image.Rect(barX, barY, card.Max.X-f.pad, barY+barHeight), barRadius)

	baseline += f.pad + f.time.capHeight
	if len(g.Ranges) == 0 {
		f.time.draw(img, card.Min.X+f.pad, baseline, text.Message("schedule.image.power_on"), colorOn, false)
		return
	}
	for _, r := range g.Ranges {
		f.time.draw(img, card.Min.X+f.pad, baseline, rangeText(r), colorText, true)
		baseline += f.timeStep
	}
}

// Day renders every group of a day as a square PNG.
func Day(groups schedule.Groups, h Header) ([]byte, error) {
	f, err := baseFaces()
	if err != nil {
		return nil, err
	}
	gridTop := f.headerBottom()
	rows := max((len(groups)+columns-1)/columns, minRows)
	cardW := (imageSize - 2*margin - (columns-1)*gap) / columns
	cardH := (imageSize - gridTop - bottom - (rows-1)*gap) / rows
	labelWidth, lines := 0, 1
	for _, g := range groups {
		labelWidth = max(labelWidth, f.group.width(g.Name, false))
		lines = max(lines, timeLines(g))
	}
	if err := f.fitTime(lines, cardH); err != nil {
		return nil, err
	}

	img := newCanvas(imageSize, imageSize)
	drawHeader(img, f, h)
	for i, g := range groups {
		x := margin + (i%columns)*(cardW+gap)
		y := gridTop + (i/columns)*(cardH+gap)
		drawCard(img, f, g, image.Rect(x, y, x+cardW, y+cardH), labelWidth)
	}
	return encode(img)
}

// drawHourLabels draws 00, 06, 12, 18 and 24 under the bar; the end labels
// stay inside it.
func drawHourLabels(img *image.RGBA, hours *face, x, y, w int) {
	for hour := 0; hour <= 24; hour += 6 {
		label := fmt.Sprintf("%02d", hour)
		tw := hours.width(label, true)
		lx := x + w*hour/24 - tw/2
		lx = min(max(lx, x), x+w-tw)
		hours.draw(img, lx, y, label, colorMuted, true)
	}
}

// Group renders one group's day as a wide PNG: the same header, then one
// card with a large 24-hour bar and the outage times.
func Group(g schedule.Group, h Header) ([]byte, error) {
	f, err := baseFaces()
	if err != nil {
		return nil, err
	}
	if err := f.setTime(36); err != nil {
		return nil, err
	}
	hours, err := newFace("Inter-SemiBold", 21)
	if err != nil {
		return nil, err
	}

	cardY := f.headerBottom()
	cardW := imageSize - 2*margin
	labelBaseline := cardY + groupPad + f.group.capHeight
	barY := labelBaseline - f.group.capHeight/2 - groupBarHeight/2
	hoursBaseline := barY + groupBarHeight + groupHourGap + hours.capHeight
	timesTop := hoursBaseline + groupPad + f.time.capHeight
	rows := (timeLines(g) + groupColumns - 1) / groupColumns
	cardH := timesTop + (rows-1)*f.timeStep + groupPad - cardY

	img := newCanvas(imageSize, cardY+cardH+bottom)
	drawHeader(img, f, h)
	roundRect(img, image.Rect(margin, cardY, margin+cardW, cardY+cardH), cardRadius, image.NewUniform(colorCard))
	label := text.Message("schedule.group", g.Name)
	f.group.draw(img, margin+groupPad, labelBaseline, label, colorText, false)
	barX := margin + groupPad + f.group.width(label, false) + 2*labelBarGap
	barW := margin + cardW - groupPad - barX
	drawBar(img, g, image.Rect(barX, barY, barX+barW, barY+groupBarHeight), groupBarRadius)
	drawHourLabels(img, hours, barX, hoursBaseline, barW)

	columnW := (cardW - 2*groupPad) / groupColumns
	if len(g.Ranges) == 0 {
		f.time.draw(img, margin+groupPad, timesTop, text.Message("schedule.image.power_on"), colorOn, false)
	}
	for i, r := range g.Ranges {
		f.time.draw(img, margin+groupPad+(i%groupColumns)*columnW, timesTop+(i/groupColumns)*f.timeStep,
			rangeText(r), colorText, true)
	}
	return encode(img)
}
