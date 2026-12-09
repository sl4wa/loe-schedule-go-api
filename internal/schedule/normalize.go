package schedule

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Item is one dated schedule text from the provider.
type Item struct {
	SourceID int       // the API entry's id, the tiebreaker between equal stamps
	Date     Date      // the day the schedule is for
	Updated  time.Time // the "as of" stamp, provider's wall clock in UTC
	Text     string
}

// ErrUnknownPayload is returned for a response that is neither an array nor
// an object with a hydra:member array.
var ErrUnknownPayload = errors.New("schedule response must be an array or contain a hydra:member array")

// Normalize reads the schedule API response and returns one item per menu
// entry (and per child of an entry) whose text names a day and an "as of"
// time. Cloudflare ignores Vary: Accept and may serve the plain JSON variant
// (a bare array of the same items) instead of the JSON-LD hydra:member
// wrapper, so both are accepted.
func Normalize(data []byte) ([]Item, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var payload any
	if err := dec.Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode schedule response: %w", err)
	}
	var members []any
	switch v := payload.(type) {
	case []any:
		members = v
	case map[string]any:
		m, ok := v["hydra:member"].([]any)
		if !ok {
			return nil, ErrUnknownPayload
		}
		members = m
	default:
		return nil, ErrUnknownPayload
	}

	var items []Item
	for _, member := range members {
		for _, entry := range list(field(member, "menuItems")) {
			rows := append([]any{entry}, list(field(entry, "children"))...)
			for _, row := range rows {
				item, ok, err := normalizeRow(row)
				if err != nil {
					return nil, err
				}
				if ok {
					items = append(items, item)
				}
			}
		}
	}
	return items, nil
}

func field(v any, key string) any {
	if m, ok := v.(map[string]any); ok {
		return m[key]
	}
	return nil
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}

var nonBlank = regexp.MustCompile(`\S`)

func nonBlankString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok && nonBlank.MatchString(s)
}

func normalizeRow(row any) (Item, bool, error) {
	var body string
	if raw, ok := nonBlankString(field(row, "rawHtml")); ok {
		body = cleanLines(stripHTML(raw))
	} else if desc, ok := nonBlankString(field(row, "description")); ok {
		body = cleanLines(desc)
	} else {
		return Item{}, false, nil
	}
	date, ok := firstDate(body)
	if !ok {
		return Item{}, false, nil
	}
	updated, ok := FirstUpdate(body)
	if !ok {
		return Item{}, false, nil
	}
	id := sourceID(field(row, "id"))
	if id <= 0 || id > math.MaxInt32 {
		return Item{}, false, fmt.Errorf("schedule item for %s: invalid source id %d", date, id)
	}
	return Item{SourceID: int(id), Date: date, Updated: updated, Text: body}, true, nil
}

// sourceID reads the id as a number or a numeric string, 0 otherwise.
func sourceID(v any) int64 {
	var s string
	switch v := v.(type) {
	case json.Number:
		s = v.String()
	case string:
		s = strings.TrimSpace(v)
	default:
		return 0
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return int64(math.Floor(f))
}

var (
	blockTag  = regexp.MustCompile(`(?i)<[[:space:]/]*(p|div)[[:space:]/]*>`)
	breakTag  = regexp.MustCompile(`(?i)<[[:space:]/]*br[^>]*>`)
	anyTag    = regexp.MustCompile(`<[^>]*>`)
	spaceRuns = regexp.MustCompile("[ \t\v\f\r]+")
)

// stripHTML turns paragraphs, divs and line breaks into newlines and drops
// every other tag.
func stripHTML(s string) string {
	s = blockTag.ReplaceAllString(s, "\n")
	s = breakTag.ReplaceAllString(s, "\n")
	s = anyTag.ReplaceAllString(s, "")
	// One entity after another, so "&amp;lt;" ends up as "<".
	for _, e := range [][2]string{
		{"&nbsp;", " "}, {"&amp;", "&"}, {"&lt;", "<"}, {"&gt;", ">"}, {"&quot;", `"`},
		{"&apos;", "'"}, {"&#39;", "'"}, {"&#x27;", "'"},
	} {
		s = strings.ReplaceAll(s, e[0], e[1])
	}
	return s
}

// cleanLines collapses spaces, drops empty lines and puts an empty line
// after the date and "as of" header lines.
func cleanLines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var lines []string
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.Trim(spaceRuns.ReplaceAllString(line, " "), " ")
		if line == "" {
			continue
		}
		if isHeaderLine(line) {
			line += "\n"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

var (
	providerDate   = regexp.MustCompile(`[0-9]{2}\.[0-9]{2}\.[0-9]{4}`)
	providerUpdate = regexp.MustCompile(`([0-9]{2}:[0-9]{2})[ \t\r\n]+([0-9]{2}\.[0-9]{2}\.[0-9]{4})`)
)

// firstDate returns the first real DD.MM.YYYY date in s.
func firstDate(s string) (Date, bool) {
	for _, m := range providerDate.FindAllString(s, -1) {
		if t, err := time.Parse("02.01.2006", m); err == nil {
			return DateOf(t), true
		}
	}
	return Date{}, false
}

// FirstUpdate returns the first valid "HH:MM DD.MM.YYYY" stamp in s. The
// provider writes midnight at the end of a day as 24:00. The time is the
// provider's wall clock (Kyiv) in UTC, as in Item.Updated.
func FirstUpdate(s string) (time.Time, bool) {
	for _, m := range providerUpdate.FindAllStringSubmatch(s, -1) {
		day, err := time.Parse("02.01.2006", m[2])
		if err != nil {
			continue
		}
		if m[1] == "24:00" {
			return day.AddDate(0, 0, 1), true
		}
		if t, err := time.Parse("02.01.2006 15:04", m[2]+" "+m[1]); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// Latest returns the item for date with the latest "as of" stamp, the
// higher source id winning a tie.
func Latest(items []Item, date Date) (Item, bool) {
	var best Item
	found := false
	for _, it := range items {
		if it.Date != date {
			continue
		}
		if !found || it.Updated.After(best.Updated) ||
			(it.Updated.Equal(best.Updated) && it.SourceID > best.SourceID) {
			best, found = it, true
		}
	}
	return best, found
}
