package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// SavedResponse is the answer to a request made with an Idempotency-Key,
// kept to replay to a retry of the same request.
type SavedResponse struct {
	Status   int
	Location string // "" when the answer had none
	ETag     string // "" when the answer had none
	Body     []byte
}

// IdempotencyRecord is a key another request already holds.
type IdempotencyRecord struct {
	RequestHash []byte
	// Response is nil while that request is still running.
	Response *SavedResponse
}

// Keys are kept for keyTTL; a request that claimed a key and did not finish
// within inFlightTTL (its process died) no longer holds it.
const (
	keyTTL      = `interval '24 hours'`
	inFlightTTL = `interval '1 minute'`
)

const deleteExpiredKeys = `DELETE FROM idempotency_keys WHERE created_at < now() - ` + keyTTL

// claimKey inserts the key, or takes over one whose request was abandoned.
// RETURNING gives a row only when this request now holds the key.
const claimKey = `
INSERT INTO idempotency_keys (key, request_hash) VALUES ($1, $2)
ON CONFLICT (key) DO UPDATE
    SET request_hash = excluded.request_hash, created_at = now()
    WHERE idempotency_keys.status IS NULL
      AND idempotency_keys.created_at < now() - ` + inFlightTTL + `
RETURNING true`

const selectKey = `
SELECT request_hash, status, coalesce(location, ''), coalesce(etag, ''), body
FROM idempotency_keys WHERE key = $1`

// ClaimKey takes key for a request whose body hashes to hash. claimed is
// true when the caller now holds it: it runs the request, then calls
// SaveResponse, or ReleaseKey when the request failed and may be retried.
// Otherwise rec is the key's current holder: compare its RequestHash with
// hash, and replay its Response once it is not nil.
//
// Expired keys are deleted on the way, so the table holds about a day of
// keys.
func (s *Store) ClaimKey(ctx context.Context, key string, hash []byte) (rec IdempotencyRecord, claimed bool, err error) {
	if _, err := s.pool.Exec(ctx, deleteExpiredKeys); err != nil {
		return IdempotencyRecord{}, false, fmt.Errorf("delete expired idempotency keys: %w", err)
	}
	// The holder may release the key between the INSERT and the SELECT; a
	// few rounds settle it one way or the other.
	for range 3 {
		var ok bool
		err := s.pool.QueryRow(ctx, claimKey, key, hash).Scan(&ok)
		if err == nil {
			return IdempotencyRecord{}, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return IdempotencyRecord{}, false, fmt.Errorf("claim idempotency key: %w", err)
		}

		var (
			status         *int
			location, etag string
			body           []byte
		)
		err = s.pool.QueryRow(ctx, selectKey, key).Scan(&rec.RequestHash, &status, &location, &etag, &body)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return IdempotencyRecord{}, false, fmt.Errorf("load idempotency key: %w", err)
		}
		if status != nil {
			rec.Response = &SavedResponse{Status: *status, Location: location, ETag: etag, Body: body}
		}
		return rec, false, nil
	}
	return IdempotencyRecord{}, false, errors.New("claim idempotency key: released and taken again repeatedly")
}

const saveResponse = `
UPDATE idempotency_keys SET status = $2, location = nullif($3, ''), etag = nullif($4, ''), body = $5
WHERE key = $1`

// SaveResponse records the answer to the request that holds key.
func (s *Store) SaveResponse(ctx context.Context, key string, r SavedResponse) error {
	if _, err := s.pool.Exec(ctx, saveResponse, key, r.Status, r.Location, r.ETag, r.Body); err != nil {
		return fmt.Errorf("save idempotent response: %w", err)
	}
	return nil
}

// ReleaseKey forgets a key whose request failed, so a retry runs again.
func (s *Store) ReleaseKey(ctx context.Context, key string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM idempotency_keys WHERE key = $1 AND status IS NULL`, key); err != nil {
		return fmt.Errorf("release idempotency key: %w", err)
	}
	return nil
}
