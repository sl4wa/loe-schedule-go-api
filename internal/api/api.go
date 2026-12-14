// Package api is the REST API over the bot's data: the schedule texts the
// notifier saved, their images, the subscriptions and the current outages.
//
//	GET    /schedule/{date}                       a day's schedule in JSON
//	GET    /schedule/{date}/groups/{group}/image  one group's PNG
//	POST   /subscriptions                         subscribe a chat, Idempotency-Key
//	GET    /subscriptions/{chat_id}               a subscription, with ETag
//	PATCH  /subscriptions/{chat_id}               change its group, If-Match
//	DELETE /subscriptions/{chat_id}               unsubscribe
//	GET    /outages                               the current outages
//
// The API is internal: it listens on 127.0.0.1 by default and is not
// exposed to the internet.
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

	ClaimKey(ctx context.Context, key string, hash []byte) (rec store.IdempotencyRecord, claimed bool, err error)
	SaveResponse(ctx context.Context, key string, r store.SavedResponse) error
	ReleaseKey(ctx context.Context, key string) error
}

// Outages fetches the provider's current outages.
type Outages interface {
	Outages(ctx context.Context) ([]outages.Outage, error)
}

// OutagesFunc adapts a function to Outages.
type OutagesFunc func(ctx context.Context) ([]outages.Outage, error)

// Outages calls f.
func (f OutagesFunc) Outages(ctx context.Context) ([]outages.Outage, error) { return f(ctx) }

// Server holds the handlers' dependencies.
type Server struct {
	store   Store
	outages Outages
	token   string
	log     *slog.Logger

	// Now gives "today" for the image headings; the service runs with
	// TZ=Europe/Kyiv.
	Now func() time.Time
}

// New returns a server. token guards /subscriptions; it must not be empty.
func New(st Store, out Outages, token string, log *slog.Logger) *Server {
	return &Server{store: st, outages: out, token: token, log: log, Now: time.Now}
}

// Handler returns the routes with their middleware.
//
// /schedule and /outages need no token. /subscriptions carry a chat id, a
// group and maybe an address, so their routes require the bearer token.
// jsonMuxErrors gives the mux's own 404 and 405 the API's JSON error body.
func (s *Server) Handler() http.Handler {
	auth := requireToken(s.token)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /schedule/{date}", s.getSchedule)
	mux.HandleFunc("GET /schedule/{date}/groups/{group}/image", s.getGroupImage)
	mux.Handle("POST /subscriptions", auth(s.idempotent(http.HandlerFunc(s.createSubscription))))
	mux.Handle("GET /subscriptions/{chat_id}", auth(http.HandlerFunc(s.getSubscription)))
	mux.Handle("PATCH /subscriptions/{chat_id}", auth(http.HandlerFunc(s.patchSubscription)))
	mux.Handle("DELETE /subscriptions/{chat_id}", auth(http.HandlerFunc(s.deleteSubscription)))
	mux.HandleFunc("GET /outages", s.getOutages)

	// Outermost first: the log sees the status recover wrote.
	return chain(mux, logRequests(s.log), recoverPanics(s.log), jsonMuxErrors)
}
