package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
)

// Photo is a rendered schedule image. Every recipient of one image shares
// the same *Photo in a Pass, so it is stored once and uploaded once.
type Photo struct {
	Name string // "2026-02-13.png" or "2026-02-13-1.1.png"
	Data []byte
}

// Delivery is one message to one chat: the photo caption, or the HTML text
// when the batch has no photo.
type Delivery struct {
	ChatID int64
	Text   string
}

// Batch is the deliveries of one image, or of text messages, about Day (the
// first day they show). Batches are queued in order, so a subscriber gets
// today before tomorrow.
type Batch struct {
	Photo      *Photo
	Day        schedule.Date
	Deliveries []Delivery
}

// Pass is what one notify pass saves at once.
type Pass struct {
	Today schedule.Date
	// ETag is the schedule API's new ETag; "" keeps the saved one.
	ETag string
	// Schedule is the new state for today and tomorrow; nil keeps it.
	Schedule *[2]string
	Batches  []Batch
	// Initialized are the new subscribers this pass sends the current
	// schedule to.
	Initialized []int64
}

const insertPhoto = `INSERT INTO photos (day, name, png) VALUES ($1, $2, $3) RETURNING id`

// insertDeliveries queues one batch. Joining the recipients to
// subscriptions skips a chat the bot unsubscribed after the notifier read
// the list, without failing the transaction on the foreign key. The ORDER
// BY keeps the planner's order in the ids.
const insertDeliveries = `
INSERT INTO deliveries (sub_id, photo_id, day, body)
SELECT s.id, $1, $2, r.body
FROM unnest($3::bigint[], $4::text[]) WITH ORDINALITY AS r (chat_id, body, n)
JOIN subscriptions s ON s.chat_id = r.chat_id
ORDER BY r.n`

// Enqueue saves a pass in one transaction: the ETag, the schedule state,
// the images, the deliveries and the subscribers marked initialized. Either
// all of it is saved or none, so a schedule is never recorded as handled
// without its deliveries queued.
func (s *Store) Enqueue(ctx context.Context, p Pass) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("enqueue: %w", err)
	}
	defer tx.Rollback(ctx)

	if p.ETag != "" {
		if err := saveETag(ctx, tx, p.ETag, p.Today); err != nil {
			return err
		}
	}
	if p.Schedule != nil {
		if err := saveSchedule(ctx, tx, p.Today, *p.Schedule); err != nil {
			return err
		}
	}
	photoIDs := map[*Photo]int64{}
	for _, b := range p.Batches {
		var photoID *int64
		if b.Photo != nil {
			id, ok := photoIDs[b.Photo]
			if !ok {
				err := tx.QueryRow(ctx, insertPhoto, pgDate(b.Day), b.Photo.Name, b.Photo.Data).Scan(&id)
				if err != nil {
					return fmt.Errorf("enqueue photo %s: %w", b.Photo.Name, err)
				}
				photoIDs[b.Photo] = id
			}
			photoID = &id
		}
		chats := make([]int64, len(b.Deliveries))
		bodies := make([]string, len(b.Deliveries))
		for i, d := range b.Deliveries {
			chats[i], bodies[i] = d.ChatID, d.Text
		}
		if _, err := tx.Exec(ctx, insertDeliveries, photoID, pgDate(b.Day), chats, bodies); err != nil {
			return fmt.Errorf("enqueue deliveries: %w", err)
		}
	}
	if err := execMarkInitialized(ctx, tx, p.Initialized); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("enqueue: %w", err)
	}
	return nil
}

const (
	deleteOldDeliveries = `DELETE FROM deliveries WHERE day < $1`
	deleteOldPhotos     = `DELETE FROM photos WHERE day < $1`
)

// DropBefore deletes the deliveries and images of days before today, sent or
// not: a schedule for a day that is over is not worth sending.
func (s *Store) DropBefore(ctx context.Context, today schedule.Date) (deliveries int64, err error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, fmt.Errorf("drop old deliveries: %w", err)
	}
	defer tx.Rollback(ctx)
	// Deliveries first: photos are referenced by them.
	tag, err := tx.Exec(ctx, deleteOldDeliveries, pgDate(today))
	if err != nil {
		return 0, fmt.Errorf("drop old deliveries: %w", err)
	}
	if _, err := tx.Exec(ctx, deleteOldPhotos, pgDate(today)); err != nil {
		return 0, fmt.Errorf("drop old photos: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("drop old deliveries: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Job is a delivery handed to a sender, locked until the send returns.
type Job struct {
	ID       int64
	ChatID   int64
	Text     string
	Attempts int // failed attempts before this one
	// PhotoName is "" for a text message. FileID is the photo's Telegram
	// file_id; when it is "", PhotoData holds the PNG to upload.
	PhotoName string
	FileID    string
	PhotoData []byte
}

// Outcome is what a send did, and so how its delivery is recorded.
type Outcome int

const (
	// Sent marks the delivery done.
	Sent Outcome = iota
	// Failed counts an attempt; the delivery is tried again in a later
	// pass until it runs out of attempts.
	Failed
	// Unsubscribe removes the chat, which will never accept messages
	// again; its other deliveries go with it.
	Unsubscribe
	// Later records nothing: the delivery is tried again as if never
	// taken (a rate limit, or a shutdown during the send).
	Later
)

// Result is a send's outcome.
type Result struct {
	Outcome Outcome
	// FileID is the file_id Telegram returned for an upload.
	FileID string
	// Err is the failure, saved as the delivery's last error.
	Err error
}

// selectNext takes the next delivery to send:
//
//   - not sent, with attempts left, and not tried in this pass ($2);
//   - its subscriber has no earlier delivery pending, so today's image
//     arrives before tomorrow's even with many workers;
//   - not locked by another worker (SKIP LOCKED): each worker gets a
//     different row instead of queueing behind the first.
//
// The subscription is locked FOR KEY SHARE: it does not stop the bot from
// changing the group, but a /stop waits until this delivery is recorded,
// instead of deadlocking with a worker that removes the same chat.
const selectNext = `
SELECT d.id, s.chat_id, d.body, d.attempts, d.photo_id
FROM deliveries d
JOIN subscriptions s ON s.id = d.sub_id
WHERE d.sent_at IS NULL
  AND d.attempts < $1
  AND d.id <> ALL ($2::bigint[])
  AND NOT EXISTS (
      SELECT 1 FROM deliveries e
      WHERE e.sub_id = d.sub_id
        AND e.sent_at IS NULL
        AND e.attempts < $1
        AND e.id < d.id)
ORDER BY d.id
LIMIT 1
FOR UPDATE OF d SKIP LOCKED
FOR KEY SHARE OF s SKIP LOCKED`

const (
	selectPhoto       = `SELECT name, file_id FROM photos WHERE id = $1`
	selectPhotoLocked = `SELECT name, file_id, png FROM photos WHERE id = $1 FOR UPDATE`
	updateFileID      = `UPDATE photos SET file_id = $2 WHERE id = $1 AND file_id IS NULL`
	// clock_timestamp, not now(): now() is when the transaction began,
	// before the send.
	markSent         = `UPDATE deliveries SET sent_at = clock_timestamp() WHERE id = $1`
	markFailed       = `UPDATE deliveries SET attempts = attempts + 1, last_error = $2 WHERE id = $1`
	deleteSubscriber = `DELETE FROM subscriptions WHERE chat_id = $1`
)

// finishTimeout bounds recording a send's outcome. It runs even when the
// caller's context was cancelled during the send, so a message Telegram
// accepted is not sent again.
const finishTimeout = 10 * time.Second

// Deliver takes the next pending delivery and calls send with it, all in one
// transaction, then records the result. It reports false when nothing is
// left for this pass. skip holds deliveries already tried in this pass.
//
// The delivery's row stays locked while send runs, so no other worker sends
// it twice; a crash before the commit leaves it pending, to be sent again
// (at least once). A photo without a file_id is locked too: one worker
// uploads it, the others wait for its commit and send the file_id.
func (s *Store) Deliver(ctx context.Context, maxAttempts int, skip []int64, send func(Job) Result) (Job, bool, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Job{}, false, fmt.Errorf("take delivery: %w", err)
	}
	// After the send ctx may be cancelled; the rollback must still reach
	// the server, or the connection is closed instead.
	defer tx.Rollback(context.WithoutCancel(ctx))

	if skip == nil {
		skip = []int64{}
	}
	var j Job
	var photoID *int64
	err = tx.QueryRow(ctx, selectNext, maxAttempts, skip).Scan(&j.ID, &j.ChatID, &j.Text, &j.Attempts, &photoID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, fmt.Errorf("take delivery: %w", err)
	}
	if photoID != nil {
		if err := loadPhoto(ctx, tx, *photoID, &j); err != nil {
			return j, true, err
		}
	}

	res := send(j)
	if res.Outcome == Later {
		return j, true, nil // the deferred rollback releases the row
	}

	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	if photoID != nil && j.FileID == "" && res.FileID != "" {
		if _, err := tx.Exec(fctx, updateFileID, *photoID, res.FileID); err != nil {
			return j, true, fmt.Errorf("save file_id of %s: %w", j.PhotoName, err)
		}
	}
	switch res.Outcome {
	case Sent:
		_, err = tx.Exec(fctx, markSent, j.ID)
	case Failed:
		msg := "unknown error"
		if res.Err != nil {
			msg = res.Err.Error()
		}
		_, err = tx.Exec(fctx, markFailed, j.ID, msg)
	case Unsubscribe:
		_, err = tx.Exec(fctx, deleteSubscriber, j.ChatID)
	default:
		err = fmt.Errorf("unknown outcome %d", res.Outcome)
	}
	if err != nil {
		return j, true, fmt.Errorf("record delivery %d: %w", j.ID, err)
	}
	if err := tx.Commit(fctx); err != nil {
		return j, true, fmt.Errorf("record delivery %d: %w", j.ID, err)
	}
	return j, true, nil
}

// loadPhoto fills in the job's photo. A photo already uploaded needs only
// its file_id. One that is not is locked FOR UPDATE: if another worker is
// uploading it, this waits for that commit and then reads its file_id; if
// that upload failed, this worker uploads it instead, holding the lock.
func loadPhoto(ctx context.Context, tx pgx.Tx, id int64, j *Job) error {
	var fileID *string
	if err := tx.QueryRow(ctx, selectPhoto, id).Scan(&j.PhotoName, &fileID); err != nil {
		return fmt.Errorf("load photo %d: %w", id, err)
	}
	if fileID == nil {
		err := tx.QueryRow(ctx, selectPhotoLocked, id).Scan(&j.PhotoName, &fileID, &j.PhotoData)
		if err != nil {
			return fmt.Errorf("lock photo %d: %w", id, err)
		}
	}
	if fileID != nil {
		j.FileID, j.PhotoData = *fileID, nil
	}
	return nil
}

const countPending = `SELECT count(*) FROM deliveries WHERE sent_at IS NULL AND attempts < $1`

// Pending counts the deliveries still to send.
func (s *Store) Pending(ctx context.Context, maxAttempts int) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx, countPending, maxAttempts).Scan(&n); err != nil {
		return 0, fmt.Errorf("count pending deliveries: %w", err)
	}
	return n, nil
}
