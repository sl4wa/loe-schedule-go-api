package render

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
)

var header = Header{
	Date:    schedule.Date{Year: 2026, Month: time.February, Day: 13},
	Today:   schedule.Date{Year: 2026, Month: time.February, Day: 13},
	Updated: time.Date(2026, time.February, 13, 9, 30, 0, 0, time.UTC),
}

func sampleGroups() schedule.Groups {
	var groups schedule.Groups
	for i, name := range []string{"1.1", "1.2", "2.1", "2.2", "3.1", "3.2", "4.1", "4.2", "5.1", "5.2", "6.1", "6.2"} {
		g := schedule.Group{Name: name}
		for r := range i % 4 {
			start := 60 + r*360 + i*30
			g.Ranges = append(g.Ranges, schedule.Range{Start: start, End: start + 180})
		}
		groups = append(groups, g)
	}
	return groups
}

// save writes the image next to the test's output when RENDER_DIR is set,
// to look at it.
func save(t *testing.T, name string, data []byte) {
	if dir := os.Getenv("RENDER_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDay(t *testing.T) {
	data, err := Day(sampleGroups(), header)
	if err != nil {
		t.Fatal(err)
	}
	save(t, "day.png", data)
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 1080 || b.Dy() != 1080 {
		t.Errorf("size %v, want 1080x1080", b)
	}
	if got := img.At(5, 5); got != colorPage {
		t.Errorf("page color %v", got)
	}
}

func TestGroup(t *testing.T) {
	for name, g := range map[string]schedule.Group{
		"group-power.png": {Name: "2.1"},
		"group-four.png":  sampleGroups()[3],
	} {
		data, err := Group(g, header)
		if err != nil {
			t.Fatal(err)
		}
		save(t, name, data)
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if b := img.Bounds(); b.Dx() != 1080 || b.Dy() >= 1080 {
			t.Errorf("%s: size %v, want 1080 wide and shorter than square", name, b)
		}
	}
}

func TestDayTooManyOutages(t *testing.T) {
	g := schedule.Group{Name: "1.1"}
	for i := range 12 {
		g.Ranges = append(g.Ranges, schedule.Range{Start: i * 120, End: i*120 + 60})
	}
	if _, err := Day(schedule.Groups{g}, header); !errors.Is(err, ErrDoesNotFit) {
		t.Errorf("Day = %v, want ErrDoesNotFit", err)
	}
}

// A bar narrower than four pixels has no room for ticks.
func TestDrawBarTiny(t *testing.T) {
	img := newCanvas(10, 10)
	for w := 1; w <= 4; w++ {
		drawBar(img, schedule.Group{}, image.Rect(0, 0, w, 4), 2)
	}
}

func TestHeaderTexts(t *testing.T) {
	h := header
	if got := h.heading(); got != "Сьогодні, 13.02" {
		t.Errorf("heading = %q", got)
	}
	if got := h.updated(); got != "станом на 09:30" {
		t.Errorf("updated = %q", got)
	}
	h.Date = h.Today.AddDays(1)
	h.Updated = time.Date(2026, time.February, 12, 19, 5, 0, 0, time.UTC)
	if got := h.heading(); got != "Завтра, 14.02" {
		t.Errorf("heading = %q", got)
	}
	if got := h.updated(); got != "станом на 19:05 12.02" {
		t.Errorf("updated = %q", got)
	}
	h.Date = h.Today.AddDays(5)
	if got := h.heading(); got != "18.02.2026" {
		t.Errorf("heading = %q", got)
	}
}

// BenchmarkDay measures drawing and encoding the full day image:
// go test -bench Day -benchmem ./internal/render
func BenchmarkDay(b *testing.B) {
	groups := sampleGroups()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Day(groups, header); err != nil {
			b.Fatal(err)
		}
	}
}
