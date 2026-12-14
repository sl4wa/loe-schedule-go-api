// Package store keeps the bot's state in PostgreSQL (schema.sql):
//
//	subscriptions     one row per subscribed chat
//	photos            rendered schedule images and their Telegram file_id
//	deliveries        the outbox: one message to one subscriber, until sent
//	schedule_days     the schedule texts last queued for today and tomorrow
//	schedule_etag     the schedule API ETag and the day it was saved
//	bot_offset        the next getUpdates offset
//	idempotency_keys  saved answers to POST /subscriptions retries
//
// Every change of a subscription is one UPDATE of its row, so the bot and
// the notifier never write back what the other changed. A notify pass
// commits its new schedule state, images, deliveries and newly initialized
// subscribers in one transaction; workers then take deliveries one at a time
// with SELECT … FOR UPDATE SKIP LOCKED.
package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Schema creates the tables in an empty database or schema.
//
//go:embed schema.sql
var Schema string

// PostgreSQL error codes the store acts on.
const (
	codeUniqueViolation     = "23505"
	codeForeignKeyViolation = "23503"
)

// Store is the PostgreSQL storage. It is safe for concurrent use.
type Store struct {
	pool *pgxpool.Pool
}

// minConns is the least pool size Open allows: each notify worker holds a
// connection for the whole send of a delivery.
const minConns = 10

// Open connects to the database at url, such as
// postgres://loe:loe@localhost:5433/loe?sslmode=disable.
func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = max(cfg.MaxConns, minConns)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return New(pool), nil
}

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Close closes the pool.
func (s *Store) Close() {
	s.pool.Close()
}

// Pool returns the connection pool, for tests and tools.
func (s *Store) Pool() *pgxpool.Pool {
	return s.pool
}

// querier is what both *pgxpool.Pool and pgx.Tx offer, so one statement can
// run alone or inside a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// isCode reports whether err is a PostgreSQL error with code.
func isCode(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}
