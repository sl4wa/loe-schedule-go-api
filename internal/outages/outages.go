// Package outages reports the provider's current emergency outages as a
// plain-text table.
package outages

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/text"
)

// Outage is one outage as the provider reports it.
type Outage struct {
	Start     string // "2024-03-15T08:00:00+00:00", the provider's wall clock
	End       string
	City      string
	StreetID  string
	Street    string
	Buildings []string
	Comment   string
}

// field is a JSON value read as text: a string, a number or null (""). Line
// breaks become spaces and the ends are trimmed.
type field string

var lineBreaks = regexp.MustCompile(`[\r\n]+`)

func (f *field) UnmarshalJSON(data []byte) error {
	var v any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return err
	}
	var s string
	switch v := v.(type) {
	case nil:
	case string:
		s = v
	case json.Number:
		s = v.String()
	default:
		s = string(data)
	}
	*f = field(strings.TrimSpace(lineBreaks.ReplaceAllString(s, " ")))
	return nil
}

// buildings is a list of building names, sent as an array or as one
// comma-separated string. Empty names are dropped.
type buildings []string

func (b *buildings) UnmarshalJSON(data []byte) error {
	var names []field
	if err := json.Unmarshal(data, &names); err != nil {
		var one field
		if err := json.Unmarshal(data, &one); err != nil {
			return err
		}
		for name := range strings.SplitSeq(string(one), ",") {
			names = append(names, field(strings.TrimSpace(name)))
		}
	}
	*b = nil
	for _, n := range names {
		if n != "" {
			*b = append(*b, string(n))
		}
	}
	return nil
}

type apiOutage struct {
	DateEvent  field `json:"dateEvent"`
	DatePlanIn field `json:"datePlanIn"`
	City       struct {
		Name field `json:"name"`
	} `json:"city"`
	Street struct {
		ID   field `json:"id"`
		Name field `json:"name"`
	} `json:"street"`
	BuildingNames buildings `json:"buildingNames"`
	Koment        field     `json:"koment"`
}

var decimalID = regexp.MustCompile(`^([0-9]+)\.0+$`)

// Decode reads the outages API response: a bare array or the JSON-LD
// hydra:member wrapper. An outage listed again for the same street,
// buildings and period replaces the earlier one in its place.
func Decode(data []byte) ([]Outage, error) {
	var members []apiOutage
	if err := json.Unmarshal(data, &members); err != nil {
		var wrapper struct {
			Members []apiOutage `json:"hydra:member"`
		}
		if err := json.Unmarshal(data, &wrapper); err != nil {
			return nil, fmt.Errorf("decode outages: %w", err)
		}
		members = wrapper.Members
	}

	var outages []Outage
	index := map[string]int{}
	for _, m := range members {
		o := Outage{
			Start:     string(m.DateEvent),
			End:       string(m.DatePlanIn),
			City:      string(m.City.Name),
			StreetID:  decimalID.ReplaceAllString(string(m.Street.ID), "$1"),
			Street:    string(m.Street.Name),
			Buildings: m.BuildingNames,
			Comment:   string(m.Koment),
		}
		key := strings.Join([]string{o.StreetID, strings.Join(o.Buildings, "|"), o.Start, o.End}, "\x1f")
		if i, ok := index[key]; ok {
			outages[i] = o
			continue
		}
		index[key] = len(outages)
		outages = append(outages, o)
	}
	return outages, nil
}

// ErrStatus is returned when the API answers with an HTTP error.
var ErrStatus = errors.New("HTTP error")

// Fetch GETs the outages API. client should have a timeout.
func Fetch(ctx context.Context, client *http.Client, url string) ([]Outage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("outages request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch outages: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("fetch outages: %w %d", ErrStatus, resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read outages: %w", err)
	}
	return Decode(data)
}

// parseTime reads "YYYY-MM-DDTHH:MM" (or with a space for the T) at the
// start of s, ignoring seconds and zone: the report shows the provider's
// own wall clock.
func parseTime(s string) (time.Time, error) {
	if len(s) < 16 {
		return time.Time{}, fmt.Errorf("invalid date: %q", s)
	}
	t, err := time.Parse("2006-01-02T15:04", strings.Replace(s[:16], " ", "T", 1))
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid date: %q", s)
	}
	return t, nil
}

// period is "15.03.2024 08:00 - 16:00" within a day, both full stamps
// otherwise.
func period(o Outage) (string, error) {
	start, err := parseTime(o.Start)
	if err != nil {
		return "", err
	}
	end, err := parseTime(o.End)
	if err != nil {
		return "", err
	}
	const full = "02.01.2006 15:04"
	if start.Format(time.DateOnly) == end.Format(time.DateOnly) {
		return start.Format(full) + " - " + end.Format("15:04"), nil
	}
	return start.Format(full) + " - " + end.Format(full), nil
}

// Report writes the outages as a table. Outages without a street, buildings
// or period are skipped with a warning; a period that is not a date fails
// the report.
func Report(w io.Writer, outages []Outage, log *slog.Logger) error {
	var rows [][]string
	for i, o := range outages {
		id, err := strconv.Atoi(o.StreetID)
		if err != nil || id <= 0 || o.Start == "" || o.End == "" || o.Street == "" || len(o.Buildings) == 0 {
			log.Warn("skipping outage: missing required fields", "outage", i+1)
			continue
		}
		p, err := period(o)
		if err != nil {
			return err
		}
		rows = append(rows, []string{
			text.CleanCell(o.StreetID),
			text.CleanCell(o.Street),
			text.CleanCell(strings.Join(o.Buildings, ", ")),
			p,
			text.CleanCell(o.Comment),
		})
	}
	if len(rows) == 0 {
		_, err := io.WriteString(w, "No outages found.\n")
		return err
	}
	return text.WriteTable(w, []string{"StreetID", "Street", "Buildings", "Period", "Comment"}, rows)
}
