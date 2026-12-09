// Package api serves schedules, outages and subscriptions over HTTP.
package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/outages"
	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
	"github.com/sl4wa/loe-schedule-go-api/internal/store"
)

// Store is the part of *store.Store the API uses.
type Store interface {
	ScheduleDay(ctx context.Context, day schedule.Date) (body string, ok bool, err error)
	User(ctx context.Context, chatID int64) (u store.User, ok bool, err error)
	Subscribe(ctx context.Context, chatID int64, group string) (bool, error)
	UpdateGroup(ctx context.Context, chatID int64, version int, group string) (store.User, error)
	Remove(ctx context.Context, chatID int64) (bool, error)
}

// OutagesFunc fetches the provider's current outages.
type OutagesFunc func(context.Context) ([]outages.Outage, error)

// Server holds the handlers' dependencies.
type Server struct {
	store   Store
	outages OutagesFunc
	token   string
	log     *slog.Logger

	// Image headings use the local date in Europe/Kyiv.
	Now func() time.Time
}

// New requires a nonempty token for subscription routes.
func New(st Store, out OutagesFunc, token string, log *slog.Logger) *Server {
	return &Server{store: st, outages: out, token: token, log: log, Now: time.Now}
}

// Handler requires a bearer token for all subscription routes.
func (s *Server) Handler() http.Handler {
	auth := requireToken(s.token)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /schedule/{date}", s.getSchedule)
	mux.HandleFunc("GET /schedule/{date}/groups/{group}/image", s.getGroupImage)
	mux.Handle("PUT /subscriptions/{chat_id}", auth(http.HandlerFunc(s.putSubscription)))
	mux.Handle("GET /subscriptions/{chat_id}", auth(http.HandlerFunc(s.getSubscription)))
	mux.Handle("PATCH /subscriptions/{chat_id}", auth(http.HandlerFunc(s.patchSubscription)))
	mux.Handle("DELETE /subscriptions/{chat_id}", auth(http.HandlerFunc(s.deleteSubscription)))
	mux.HandleFunc("GET /outages", s.getOutages)

	return logRequests(s.log, mux)
}
