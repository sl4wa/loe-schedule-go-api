package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ErrConflict means a subscription changed since it was read: its version
// is no longer the one given. Read it again and retry.
var ErrConflict = errors.New("subscription changed concurrently")

// User is one subscriber.
type User struct {
	ChatID      int64
	Group       string // "" when the subscriber follows every group
	Initialized bool   // false until the current schedule was sent to them
	// An address some older subscriptions hold; only the users report
	// shows it.
	StreetName string
	Building   string
	// Version is raised by every change of the subscription.
	Version int
}

const userColumns = `chat_id, coalesce(grp, ''), initialized, street_name, building, version`

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ChatID, &u.Group, &u.Initialized, &u.StreetName, &u.Building, &u.Version)
	return u, err
}

const selectUser = `SELECT ` + userColumns + ` FROM subscriptions WHERE chat_id = $1`

// User loads one subscriber; ok is false when the chat is not subscribed.
func (s *Store) User(ctx context.Context, chatID int64) (u User, ok bool, err error) {
	u, err = scanUser(s.pool.QueryRow(ctx, selectUser, chatID))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, false, nil
	}
	if err != nil {
		return User{}, false, fmt.Errorf("load subscriber %d: %w", chatID, err)
	}
	return u, true, nil
}

const selectUsers = `SELECT ` + userColumns + ` FROM subscriptions ORDER BY chat_id`

// Users loads every subscriber, sorted by chat id.
func (s *Store) Users(ctx context.Context) ([]User, error) {
	rows, err := s.pool.Query(ctx, selectUsers)
	if err != nil {
		return nil, fmt.Errorf("load subscribers: %w", err)
	}
	users, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (User, error) { return scanUser(row) })
	if err != nil {
		return nil, fmt.Errorf("load subscribers: %w", err)
	}
	return users, nil
}

const insertSubscription = `
INSERT INTO subscriptions (chat_id, grp) VALUES ($1, $2)
ON CONFLICT (chat_id) DO NOTHING`

// Subscribe adds a new subscriber who follows group, or every group when
// group is "". It reports false when the chat was already subscribed; that
// subscription is left as it is.
func (s *Store) Subscribe(ctx context.Context, chatID int64, group string) (bool, error) {
	tag, err := s.pool.Exec(ctx, insertSubscription, chatID, nullIfEmpty(group))
	if err != nil {
		return false, fmt.Errorf("subscribe %d: %w", chatID, err)
	}
	return tag.RowsAffected() == 1, nil
}

const insertWithGroup = `INSERT INTO subscriptions (chat_id, grp) VALUES ($1, $2)`

const updateGroup = `
UPDATE subscriptions SET grp = $3, version = version + 1
WHERE chat_id = $1 AND version = $2
RETURNING ` + userColumns

// UpdateGroup makes the subscriber follow group, or every group when group
// is "", if the subscription is still at version. It returns the updated
// subscription, or ErrConflict when the subscription changed or is gone.
func (s *Store) UpdateGroup(ctx context.Context, chatID int64, version int, group string) (User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, updateGroup, chatID, version, nullIfEmpty(group)))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrConflict
	}
	if err != nil {
		return User{}, fmt.Errorf("set group of %d: %w", chatID, err)
	}
	return u, nil
}

// setGroupTries bounds SetGroup's retries; each one means another writer
// changed the same subscription in between.
const setGroupTries = 5

// SetGroup makes the subscriber follow group, or every group when group is
// "", subscribing the chat if needed. It returns the group followed before.
//
// It reads the subscription and updates it only at the version it read
// (optimistic locking), retrying when the notifier or a second bot changed
// it in between.
func (s *Store) SetGroup(ctx context.Context, chatID int64, group string) (previous string, err error) {
	for range setGroupTries {
		u, ok, err := s.User(ctx, chatID)
		if err != nil {
			return "", err
		}
		if !ok {
			_, err := s.pool.Exec(ctx, insertWithGroup, chatID, nullIfEmpty(group))
			if isCode(err, codeUniqueViolation) {
				continue // subscribed meanwhile: update that row instead
			}
			if err != nil {
				return "", fmt.Errorf("subscribe %d with group: %w", chatID, err)
			}
			return "", nil
		}
		_, err = s.UpdateGroup(ctx, chatID, u.Version, group)
		if errors.Is(err, ErrConflict) {
			continue
		}
		if err != nil {
			return "", err
		}
		return u.Group, nil
	}
	return "", fmt.Errorf("set group of %d: %w", chatID, ErrConflict)
}

const markInitialized = `
UPDATE subscriptions SET initialized = true, version = version + 1
WHERE chat_id = ANY ($1) AND NOT initialized`

// MarkInitialized records that the subscribers were sent the current
// schedule. A chat that is no longer subscribed changes nothing: the update
// touches only rows that exist.
func (s *Store) MarkInitialized(ctx context.Context, chatIDs ...int64) error {
	return execMarkInitialized(ctx, s.pool, chatIDs)
}

func execMarkInitialized(ctx context.Context, q querier, chatIDs []int64) error {
	if len(chatIDs) == 0 {
		return nil
	}
	if _, err := q.Exec(ctx, markInitialized, chatIDs); err != nil {
		return fmt.Errorf("mark subscribers initialized: %w", err)
	}
	return nil
}

const deleteSubscription = `DELETE FROM subscriptions WHERE chat_id = $1`

// Remove unsubscribes the chat; it reports whether it was subscribed. Its
// undelivered messages go with it (ON DELETE CASCADE).
func (s *Store) Remove(ctx context.Context, chatID int64) (bool, error) {
	tag, err := s.pool.Exec(ctx, deleteSubscription, chatID)
	if err != nil {
		return false, fmt.Errorf("unsubscribe %d: %w", chatID, err)
	}
	return tag.RowsAffected() == 1, nil
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
