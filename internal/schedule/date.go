// Package schedule turns the provider's schedule API response into dated
// schedule texts and parses the per-group outage hours out of them.
package schedule

import (
	"fmt"
	"time"
)

// Date is a calendar day, comparable with ==.
type Date struct {
	Year  int
	Month time.Month
	Day   int
}

// ParseDate reads the YYYY-MM-DD date at the start of s; anything after it,
// such as the time in "2026-02-13T09:30:00", is ignored.
func ParseDate(s string) (Date, error) {
	if len(s) > 10 {
		s = s[:10]
	}
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return Date{}, fmt.Errorf("parse date: %w", err)
	}
	return DateOf(t), nil
}

// DateOf returns the calendar day of t in t's location.
func DateOf(t time.Time) Date {
	y, m, d := t.Date()
	return Date{Year: y, Month: m, Day: d}
}

// AddDays returns the day n days later.
func (d Date) AddDays(n int) Date {
	return DateOf(time.Date(d.Year, d.Month, d.Day+n, 0, 0, 0, 0, time.UTC))
}

// String formats the date as YYYY-MM-DD.
func (d Date) String() string {
	return fmt.Sprintf("%04d-%02d-%02d", d.Year, d.Month, d.Day)
}

// Provider formats the date the way the provider writes it: DD.MM.YYYY.
func (d Date) Provider() string {
	return fmt.Sprintf("%02d.%02d.%04d", d.Day, d.Month, d.Year)
}

// Short formats the date as DD.MM.
func (d Date) Short() string {
	return fmt.Sprintf("%02d.%02d", d.Day, d.Month)
}
