package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ErrConflict means the subscription changed or disappeared.
var ErrConflict = errors.New("subscription changed concurrently")

// User is one subscriber.
type User struct {
	ChatID      int64
	Group       string // "" when the subscriber follows every group
	Initialized bool   // true once the first schedule is queued
	Version     int
}

const userColumns = `chat_id, coalesce(grp, ''), initialized, version`

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ChatID, &u.Group, &u.Initialized, &u.Version)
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
INSERT INTO subscriptions (chat_id, grp) VALUES ($1, NULLIF($2, ''))
ON CONFLICT (chat_id) DO NOTHING`

// Subscribe creates a subscription and reports whether it was new. An empty group selects all groups.
func (s *Store) Subscribe(ctx context.Context, chatID int64, group string) (bool, error) {
	tag, err := s.pool.Exec(ctx, insertSubscription, chatID, group)
	if err != nil {
		return false, fmt.Errorf("subscribe %d: %w", chatID, err)
	}
	return tag.RowsAffected() == 1, nil
}

const updateGroup = `
UPDATE subscriptions SET grp = NULLIF($3, ''), version = version + 1
WHERE chat_id = $1 AND version = $2
RETURNING ` + userColumns

// UpdateGroup returns ErrConflict if the version changed or the chat unsubscribed.
func (s *Store) UpdateGroup(ctx context.Context, chatID int64, version int, group string) (User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, updateGroup, chatID, version, group))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrConflict
	}
	if err != nil {
		return User{}, fmt.Errorf("set group of %d: %w", chatID, err)
	}
	return u, nil
}

const setGroupTries = 5

// SetGroup subscribes the chat if needed and returns the previous group. It retries version conflicts.
func (s *Store) SetGroup(ctx context.Context, chatID int64, group string) (previous string, err error) {
	for range setGroupTries {
		u, ok, err := s.User(ctx, chatID)
		if err != nil {
			return "", err
		}
		if !ok {
			created, err := s.Subscribe(ctx, chatID, group)
			if err != nil || created {
				return "", err
			}
			continue // Another caller subscribed this chat first.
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

const deleteSubscription = `DELETE FROM subscriptions WHERE chat_id = $1`

// Remove deletes the subscription and pending deliveries. It reports whether the chat was subscribed.
func (s *Store) Remove(ctx context.Context, chatID int64) (bool, error) {
	tag, err := s.pool.Exec(ctx, deleteSubscription, chatID)
	if err != nil {
		return false, fmt.Errorf("unsubscribe %d: %w", chatID, err)
	}
	return tag.RowsAffected() == 1, nil
}
