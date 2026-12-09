package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
)

const selectOffset = `SELECT update_offset FROM bot_offset`

// Offset returns the saved getUpdates offset; ok is false when none is saved.
func (s *Store) Offset(ctx context.Context) (offset int64, ok bool, err error) {
	err = s.pool.QueryRow(ctx, selectOffset).Scan(&offset)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("load bot offset: %w", err)
	}
	return offset, true, nil
}

const upsertOffset = `
INSERT INTO bot_offset (update_offset) VALUES ($1)
ON CONFLICT (id) DO UPDATE SET update_offset = excluded.update_offset`

// SaveOffset saves the next getUpdates offset.
func (s *Store) SaveOffset(ctx context.Context, offset int64) error {
	if _, err := s.pool.Exec(ctx, upsertOffset, offset); err != nil {
		return fmt.Errorf("save bot offset: %w", err)
	}
	return nil
}

const selectETag = `SELECT etag, day FROM schedule_etag`

// ETag returns the saved schedule API ETag and the day it was saved
// (YYYY-MM-DD), both empty when there is none.
func (s *Store) ETag(ctx context.Context) (etag, day string, err error) {
	var d time.Time
	err = s.pool.QueryRow(ctx, selectETag).Scan(&etag, &d)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("load schedule etag: %w", err)
	}
	return etag, d.Format(time.DateOnly), nil
}

const upsertETag = `
INSERT INTO schedule_etag (etag, day) VALUES ($1, $2)
ON CONFLICT (id) DO UPDATE SET etag = excluded.etag, day = excluded.day`

func saveETag(ctx context.Context, q querier, etag string, day schedule.Date) error {
	if _, err := q.Exec(ctx, upsertETag, etag, pgDate(day)); err != nil {
		return fmt.Errorf("save schedule etag: %w", err)
	}
	return nil
}

const selectSchedule = `SELECT day, body FROM schedule_days WHERE day IN ($1, $2)`

// Schedule returns the texts last queued for today and tomorrow; a day with
// nothing saved is "".
func (s *Store) Schedule(ctx context.Context, today schedule.Date) ([2]string, error) {
	var texts [2]string
	rows, err := s.pool.Query(ctx, selectSchedule, pgDate(today), pgDate(today.AddDays(1)))
	if err != nil {
		return texts, fmt.Errorf("load schedule state: %w", err)
	}
	var day time.Time
	var body string
	_, err = pgx.ForEachRow(rows, []any{&day, &body}, func() error {
		for i := range texts {
			if schedule.DateOf(day) == today.AddDays(i) {
				texts[i] = body
			}
		}
		return nil
	})
	if err != nil {
		return texts, fmt.Errorf("load schedule state: %w", err)
	}
	return texts, nil
}

const selectScheduleDay = `SELECT body FROM schedule_days WHERE day = $1`

// ScheduleDay returns the text last queued for day; ok is false when none
// is saved. Only today and tomorrow are kept, so any other day has none.
func (s *Store) ScheduleDay(ctx context.Context, day schedule.Date) (body string, ok bool, err error) {
	err = s.pool.QueryRow(ctx, selectScheduleDay, pgDate(day)).Scan(&body)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("load schedule for %s: %w", day, err)
	}
	return body, true, nil
}

const (
	deleteSchedule = `DELETE FROM schedule_days`
	insertSchedule = `INSERT INTO schedule_days (day, body) VALUES ($1, $2)`
)

// saveSchedule replaces the state with the texts for today and tomorrow; ""
// saves nothing for that day.
func saveSchedule(ctx context.Context, q querier, today schedule.Date, texts [2]string) error {
	if _, err := q.Exec(ctx, deleteSchedule); err != nil {
		return fmt.Errorf("save schedule state: %w", err)
	}
	for i, t := range texts {
		if t == "" {
			continue
		}
		if _, err := q.Exec(ctx, insertSchedule, pgDate(today.AddDays(i)), t); err != nil {
			return fmt.Errorf("save schedule state: %w", err)
		}
	}
	return nil
}

// pgDate is d as a date parameter: midnight UTC, which pgx sends as that
// calendar day.
func pgDate(d schedule.Date) time.Time {
	return time.Date(d.Year, d.Month, d.Day, 0, 0, 0, 0, time.UTC)
}
