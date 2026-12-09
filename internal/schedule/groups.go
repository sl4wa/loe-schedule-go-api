package schedule

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Range is one outage, [Start, End) in minutes from midnight.
type Range struct {
	Start, End int
}

// String formats the range as "07:00-10:00".
func (r Range) String() string {
	return clock(r.Start) + "-" + clock(r.End)
}

func clock(minutes int) string {
	return fmt.Sprintf("%02d:%02d", minutes/60, minutes%60)
}

// Group is one queue's outages for a day; no ranges means power all day.
type Group struct {
	Name   string
	Ranges []Range
}

// SameHours reports whether two groups have the same outages.
func (g Group) SameHours(o Group) bool {
	return slices.Equal(g.Ranges, o.Ranges)
}

// Hours formats the outages as "07:00-10:00, 16:00-18:00" for the log.
func (g Group) Hours() string {
	if len(g.Ranges) == 0 {
		return "no outages"
	}
	parts := make([]string, len(g.Ranges))
	for i, r := range g.Ranges {
		parts[i] = r.String()
	}
	return strings.Join(parts, ", ")
}

// Groups is a day's group schedule in the provider's order.
type Groups []Group

// Find returns the named group.
func (gs Groups) Find(name string) (Group, bool) {
	for _, g := range gs {
		if g.Name == name {
			return g, true
		}
	}
	return Group{}, false
}

var (
	groupName = regexp.MustCompile(`^\d+\.\d+$`)
	groupLine = regexp.MustCompile(`^Група (\d+\.\d+)\. (?:Електроенергія (є)|Електроенергії немає ((?:з \d\d:\d\d до \d\d:\d\d)(?:, з \d\d:\d\d до \d\d:\d\d)*))\.$`)
	rangeText = regexp.MustCompile(`з (\d\d:\d\d) до (\d\d:\d\d)`)
)

// ValidGroupName reports whether s is a group name such as "1.1".
func ValidGroupName(s string) bool {
	return groupName.MatchString(s)
}

// minutes converts HH:MM to minutes from midnight; 24:00 is the end of the
// day.
func minutes(hhmm string) (int, bool) {
	if hhmm == "24:00" {
		return 24 * 60, true
	}
	t, err := time.Parse("15:04", hhmm)
	if err != nil {
		return 0, false
	}
	return t.Hour()*60 + t.Minute(), true
}

// parseGroupLine reads "Група 1.1. Електроенергія є." or
// "Група 1.1. Електроенергії немає з 07:00 до 10:00, з 16:00 до 18:00.".
func parseGroupLine(line string) (Group, bool) {
	m := groupLine.FindStringSubmatch(line)
	if m == nil {
		return Group{}, false
	}
	g := Group{Name: m[1]}
	if m[2] != "" {
		return g, true
	}
	for _, r := range rangeText.FindAllStringSubmatch(m[3], -1) {
		start, ok1 := minutes(r[1])
		end, ok2 := minutes(r[2])
		if !ok1 || !ok2 || start >= end {
			return Group{}, false
		}
		g.Ranges = append(g.Ranges, Range{Start: start, End: end})
	}
	return g, true
}

func isHeaderLine(line string) bool {
	return strings.HasPrefix(line, "Графік погодинних відключень на ") ||
		strings.HasPrefix(line, "Інформація станом на ")
}

// ParseGroups reads the per-group lines of a schedule text. It reports false
// unless every other line is understood and there is at least one group:
// such a text, for example a free-form announcement, is sent as it is.
func ParseGroups(s string) (Groups, bool) {
	var groups Groups
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || isHeaderLine(line) {
			continue
		}
		g, ok := parseGroupLine(line)
		if !ok {
			return nil, false
		}
		groups = append(groups, g)
	}
	return groups, len(groups) > 0
}
