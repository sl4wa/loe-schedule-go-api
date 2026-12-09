package api

import (
	"fmt"
	"net/http"
	"strconv"
	"time"
	_ "time/tzdata" // Europe/Kyiv without the system's zone files

	"github.com/sl4wa/loe-schedule-go-api/internal/render"
	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
)

// kyiv is the provider's zone: its "as of" stamps are Kyiv wall clock.
var kyiv = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		panic(err) // time/tzdata is linked in
	}
	return loc
}()

// scheduleJSON is a day's schedule:
//
//	{"date": "2026-02-13", "updated": "2026-02-13T09:30:00+02:00",
//	 "groups": [{"group": "1.1", "outages": [{"from": "07:00", "to": "10:00"}]}]}
//
// A text that does not parse into groups, such as an announcement, comes in
// "text" with empty "groups".
type scheduleJSON struct {
	Date    string      `json:"date"`
	Updated *time.Time  `json:"updated,omitempty"`
	Text    string      `json:"text,omitempty"`
	Groups  []groupJSON `json:"groups"`
}

type groupJSON struct {
	Group   string      `json:"group"`
	Outages []rangeJSON `json:"outages"` // empty: power all day
}

type rangeJSON struct {
	From string `json:"from"`
	To   string `json:"to"` // "24:00" is the end of the day
}

// parseDate reads a {date} path value: exactly YYYY-MM-DD.
func parseDate(s string) (schedule.Date, bool) {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return schedule.Date{}, false
	}
	return schedule.DateOf(t), true
}

// updatedAt is the text's "as of" stamp in Kyiv time.
func updatedAt(text string) (time.Time, bool) {
	t, ok := schedule.FirstUpdate(text)
	if !ok {
		return time.Time{}, false
	}
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, kyiv), true
}

// loadDay reads {date} and its saved text. It answers the request itself
// and returns false when there is nothing to serve.
func (s *Server) loadDay(w http.ResponseWriter, r *http.Request) (schedule.Date, string, bool) {
	day, ok := parseDate(r.PathValue("date"))
	if !ok {
		writeError(w, http.StatusBadRequest, "date must be YYYY-MM-DD")
		return day, "", false
	}
	text, ok, err := s.store.ScheduleDay(r.Context(), day)
	if err != nil {
		s.internalError(w, r, err)
		return day, "", false
	}
	if !ok {
		// Only today's and tomorrow's schedules are kept.
		writeError(w, http.StatusNotFound, "no schedule for %s", day)
		return day, "", false
	}
	return day, text, true
}

// getSchedule serves GET /schedule/{date}. The ETag is a hash of the text:
// 304 until the notifier saves a different schedule for the day.
func (s *Server) getSchedule(w http.ResponseWriter, r *http.Request) {
	day, text, ok := s.loadDay(w, r)
	if !ok {
		return
	}
	etag := contentETag(text)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-cache") // store, but revalidate
	if noneMatch(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	resp := scheduleJSON{Date: day.String(), Groups: []groupJSON{}}
	if t, ok := updatedAt(text); ok {
		resp.Updated = &t
	}
	groups, ok := schedule.ParseGroups(text)
	if !ok {
		resp.Text = text
	}
	for _, g := range groups {
		gj := groupJSON{Group: g.Name, Outages: []rangeJSON{}}
		for _, rg := range g.Ranges {
			gj.Outages = append(gj.Outages, rangeJSON{From: clock(rg.Start), To: clock(rg.End)})
		}
		resp.Groups = append(resp.Groups, gj)
	}
	writeJSON(w, http.StatusOK, resp)
}

// clock formats minutes from midnight as HH:MM.
func clock(minutes int) string {
	return fmt.Sprintf("%02d:%02d", minutes/60, minutes%60)
}

// getGroupImage serves GET /schedule/{date}/groups/{group}/image: the PNG
// the bot sends a subscriber of the group. ServeMux wildcards are whole
// segments, so the path cannot end in {group}.png. The ETag covers what the
// image shows: the text, the group and today, which sets its heading.
func (s *Server) getGroupImage(w http.ResponseWriter, r *http.Request) {
	group := r.PathValue("group")
	if !schedule.ValidGroupName(group) {
		writeError(w, http.StatusBadRequest, "group must look like 2.1")
		return
	}
	day, text, ok := s.loadDay(w, r)
	if !ok {
		return
	}
	groups, ok := schedule.ParseGroups(text)
	if !ok {
		writeError(w, http.StatusNotFound, "the schedule for %s has no groups", day)
		return
	}
	g, ok := groups.Find(group)
	if !ok {
		writeError(w, http.StatusNotFound, "no group %s in the schedule for %s", group, day)
		return
	}
	today := schedule.DateOf(s.Now())
	etag := contentETag(text + "\x00" + group + "\x00" + today.String())
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-cache")
	if noneMatch(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	updated, _ := schedule.FirstUpdate(text)
	png, err := render.Group(g, render.Header{Date: day, Today: today, Updated: updated})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Length", strconv.Itoa(len(png)))
	w.Write(png)
}

// outageJSON is one outage as the provider reports it; start and end are
// the provider's own strings.
type outageJSON struct {
	Start     string   `json:"start"`
	End       string   `json:"end"`
	City      string   `json:"city"`
	StreetID  string   `json:"street_id"`
	Street    string   `json:"street"`
	Buildings []string `json:"buildings"`
	Comment   string   `json:"comment"`
}

// getOutages serves GET /outages, fetched from the provider on each request.
func (s *Server) getOutages(w http.ResponseWriter, r *http.Request) {
	list, err := s.outages.Outages(r.Context())
	if err != nil {
		s.log.Error("fetch outages", "err", err)
		writeError(w, http.StatusBadGateway, "the outages API failed")
		return
	}
	resp := struct {
		Outages []outageJSON `json:"outages"`
	}{Outages: []outageJSON{}}
	for _, o := range list {
		b := o.Buildings
		if b == nil {
			b = []string{}
		}
		resp.Outages = append(resp.Outages, outageJSON{
			Start: o.Start, End: o.End, City: o.City, StreetID: o.StreetID,
			Street: o.Street, Buildings: b, Comment: o.Comment,
		})
	}
	writeJSON(w, http.StatusOK, resp)
}

// internalError logs err and answers 500 without its details.
func (s *Server) internalError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}
