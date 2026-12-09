package schedule

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/text"
)

// tsv formats items as "id<TAB>date<TAB>stamp<TAB>text" lines, the format of
// the golden file.
func tsv(items []Item) string {
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "%d\t%s\t%s\t%s\n", it.SourceID, it.Date,
			it.Updated.Format("200601021504"), text.EscapeTSV(it.Text))
	}
	return b.String()
}

func TestNormalizeGolden(t *testing.T) {
	input, err := os.ReadFile("testdata/hydra_input.json")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/hydra_expected.tsv")
	if err != nil {
		t.Fatal(err)
	}

	// The same items as a bare array, the variant Cloudflare may serve.
	var wrapper struct {
		Members json.RawMessage `json:"hydra:member"`
	}
	if err := json.Unmarshal(input, &wrapper); err != nil {
		t.Fatal(err)
	}

	for name, data := range map[string][]byte{"hydra": input, "array": wrapper.Members} {
		t.Run(name, func(t *testing.T) {
			items, err := Normalize(data)
			if err != nil {
				t.Fatal(err)
			}
			if got := tsv(items); got != string(want) {
				t.Errorf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestNormalize(t *testing.T) {
	tests := []struct {
		name string
		json string
		want string
	}{
		{
			name: "children and description",
			json: `{"hydra:member":[{"menuItems":[{"id":241,"name":"Arhiv","children":[
				{"id":11,"description":"Графік погодинних відключень на 13.02.2026\nІнформація станом на 09:30 13.02.2026\nChild row"},
				{"id":12,"rawHtml":"<p>Графік погодинних відключень на 14.02.2026</p><p>Інформація станом на 10:00 13.02.2026</p><p>Child raw row</p>"}]}]}]}`,
			want: "11\t2026-02-13\t202602130930\tГрафік погодинних відключень на 13.02.2026\\n\\nІнформація станом на 09:30 13.02.2026\\n\\nChild row\n" +
				"12\t2026-02-14\t202602131000\tГрафік погодинних відключень на 14.02.2026\\n\\nІнформація станом на 10:00 13.02.2026\\n\\nChild raw row\n",
		},
		{
			name: "rawHtml wins over description",
			json: `[{"menuItems":[{"id":20,
				"rawHtml":"<p>Графік погодинних відключень на 13.02.2026</p><p>Інформація станом на 09:30 13.02.2026</p><p>Raw schedule</p>",
				"description":"Графік погодинних відключень на 14.02.2026\nІнформація станом на 10:00 13.02.2026\nDescription schedule"}]}]`,
			want: "20\t2026-02-13\t202602130930\tГрафік погодинних відключень на 13.02.2026\\n\\nІнформація станом на 09:30 13.02.2026\\n\\nRaw schedule\n",
		},
		{
			name: "entities and breaks",
			json: `[{"menuItems":[{"id":"7.0","rawHtml":"<DIV>на 13.02.2026<BR/>станом на 24:00 12.02.2026</div><p>a &amp;lt; b&nbsp;&quot;c&#39;</p>"}]}]`,
			want: "7\t2026-02-13\t202602130000\tна 13.02.2026\\nстаном на 24:00 12.02.2026\\na < b \"c'\n",
		},
		{
			name: "no date or stamp",
			json: `[{"menuItems":[{"id":1,"description":"Графік на 31.02.2026, станом на 25:00 13.02.2026"}]}]`,
			want: "",
		},
		{name: "empty", json: `{"hydra:member":[]}`, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			items, err := Normalize([]byte(tt.json))
			if err != nil {
				t.Fatal(err)
			}
			if got := tsv(items); got != tt.want {
				t.Errorf("got:\n%q\nwant:\n%q", got, tt.want)
			}
		})
	}
}

func TestNormalizeRejectsUnknownPayload(t *testing.T) {
	for _, payload := range []string{`{}`, `{"hydra:member":{}}`, `"error"`} {
		if _, err := Normalize([]byte(payload)); !errors.Is(err, ErrUnknownPayload) {
			t.Errorf("Normalize(%s) = %v, want ErrUnknownPayload", payload, err)
		}
	}
	if _, err := Normalize([]byte(`{"hydra:member": [`)); err == nil {
		t.Error("Normalize accepted malformed JSON")
	}
}

func TestLatest(t *testing.T) {
	day := Date{2026, time.February, 13}
	at := func(hhmm string) time.Time {
		tm, _ := time.Parse("2006-01-02 15:04", "2026-02-13 "+hhmm)
		return tm
	}
	items := []Item{
		{SourceID: 5, Date: day, Updated: at("09:00"), Text: "old"},
		{SourceID: 3, Date: day, Updated: at("10:00"), Text: "lower id"},
		{SourceID: 4, Date: day, Updated: at("10:00"), Text: "higher id"},
		{SourceID: 9, Date: day.AddDays(1), Updated: at("11:00"), Text: "tomorrow"},
	}
	got, ok := Latest(items, day)
	if !ok || got.Text != "higher id" {
		t.Errorf("Latest = %+v, %v", got, ok)
	}
	if _, ok := Latest(items, day.AddDays(2)); ok {
		t.Error("Latest found an item for a day without one")
	}
}

func TestParseGroups(t *testing.T) {
	tests := []struct {
		name string
		text string
		want Groups
		ok   bool
	}{
		{
			name: "groups",
			text: "Графік погодинних відключень на 13.02.2026\n\nІнформація станом на 09:30 13.02.2026\n\n" +
				"Група 1.1. Електроенергії немає з 07:00 до 10:00, з 22:00 до 24:00.\n Група 2.1. Електроенергія є. ",
			want: Groups{{Name: "1.1", Ranges: []Range{{420, 600}, {1320, 1440}}}, {Name: "2.1"}},
			ok:   true,
		},
		{name: "announcement", text: "Графік на 13.02.2026\nУвага: зміни", ok: false},
		{name: "headers only", text: "Інформація станом на 09:30 13.02.2026", ok: false},
		{name: "end before start", text: "Група 1.1. Електроенергії немає з 10:00 до 07:00.", ok: false},
		{name: "bad time", text: "Група 1.1. Електроенергії немає з 07:60 до 10:00.", ok: false},
		{name: "missing dot", text: "Група 1.1. Електроенергії немає з 07:00 до 10:00", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ParseGroups(tt.text)
			if ok != tt.ok || fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Errorf("ParseGroups = %v, %v; want %v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestValidGroupName(t *testing.T) {
	for name, want := range map[string]bool{
		"1.1": true, "12.3": true, "1": false, "1.": false, ".1": false,
		"1.1.1": false, "abc": false, "1.1 2.1": false, "": false,
	} {
		if got := ValidGroupName(name); got != want {
			t.Errorf("ValidGroupName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestParseDate(t *testing.T) {
	d, err := ParseDate("2026-02-13T09:30:00")
	if err != nil || d != (Date{2026, time.February, 13}) {
		t.Errorf("ParseDate = %v, %v", d, err)
	}
	if d.AddDays(16).String() != "2026-03-01" || d.Provider() != "13.02.2026" {
		t.Errorf("date arithmetic or format is wrong: %s %s", d.AddDays(16), d.Provider())
	}
	if _, err := ParseDate("13.02.2026"); err == nil {
		t.Error("ParseDate accepted a provider date")
	}
}

// BenchmarkNormalize measures decoding and cleaning one API response:
// go test -bench Normalize -benchmem ./internal/schedule
func BenchmarkNormalize(b *testing.B) {
	data, err := os.ReadFile("testdata/hydra_input.json")
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Normalize(data); err != nil {
			b.Fatal(err)
		}
	}
}
