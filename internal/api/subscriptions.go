package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
	"github.com/sl4wa/loe-schedule-go-api/internal/store"
)

// subscriptionJSON is one subscription:
//
//	{"chat_id": 42, "group": "2.1"}
//
// "group" is null for a subscriber of every group; the address fields come
// only with the older subscriptions that have one. The version is not in
// the body: it is the ETag.
type subscriptionJSON struct {
	ChatID     int64   `json:"chat_id"`
	Group      *string `json:"group"`
	StreetName string  `json:"street_name,omitempty"`
	Building   string  `json:"building,omitempty"`
}

func newSubscriptionJSON(u store.User) subscriptionJSON {
	return subscriptionJSON{ChatID: u.ChatID, Group: nullIfEmpty(u.Group), StreetName: u.StreetName, Building: u.Building}
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func subscriptionPath(chatID int64) string {
	return "/subscriptions/" + strconv.FormatInt(chatID, 10)
}

// parseChatID reads the {chat_id} path value; Telegram chat ids are
// non-zero and negative for groups.
func parseChatID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("chat_id"), 10, 64)
	if err != nil || id == 0 {
		writeError(w, http.StatusBadRequest, "chat_id must be a non-zero integer")
		return 0, false
	}
	return id, true
}

// readGroup validates an optional "group": absent or null is every group
// (""), a string must be a group name such as 2.1.
func readGroup(o optionalString) (string, error) {
	if o.Value == nil {
		return "", nil
	}
	if !schedule.ValidGroupName(*o.Value) {
		return "", unprocessable("group must look like 2.1 or be null")
	}
	return *o.Value, nil
}

// createSubscription serves POST /subscriptions:
//
//	{"chat_id": 42, "group": "2.1"}   group may be absent or null
//
// 201 with Location and the subscription; 409 when the chat is already
// subscribed, since its existing subscription, maybe with another group, is
// kept.
func (s *Server) createSubscription(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChatID *int64         `json:"chat_id"`
		Group  optionalString `json:"group"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeRequestError(w, err)
		return
	}
	if req.ChatID == nil || *req.ChatID == 0 {
		writeRequestError(w, unprocessable("chat_id is required and must not be 0"))
		return
	}
	group, err := readGroup(req.Group)
	if err != nil {
		writeRequestError(w, err)
		return
	}
	chatID := *req.ChatID

	created, err := s.store.Subscribe(r.Context(), chatID, group)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	// Location names the subscription in both cases: the new one, or the
	// one in the way.
	w.Header().Set("Location", subscriptionPath(chatID))
	if !created {
		writeError(w, http.StatusConflict, "chat %d is already subscribed", chatID)
		return
	}
	w.Header().Set("ETag", versionETag(1)) // a new row starts at version 1
	writeJSON(w, http.StatusCreated, subscriptionJSON{ChatID: chatID, Group: nullIfEmpty(group)})
}

// getSubscription serves GET /subscriptions/{chat_id}. The ETag is the
// row's version, the one PATCH wants back in If-Match.
func (s *Server) getSubscription(w http.ResponseWriter, r *http.Request) {
	chatID, ok := parseChatID(w, r)
	if !ok {
		return
	}
	u, ok, err := s.store.User(r.Context(), chatID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "chat %d is not subscribed", chatID)
		return
	}
	etag := versionETag(u.Version)
	w.Header().Set("ETag", etag)
	if noneMatch(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, http.StatusOK, newSubscriptionJSON(u))
}

// patchSubscription serves PATCH /subscriptions/{chat_id}:
//
//	If-Match: "3"
//	{"group": "2.1"}   or {"group": null} for every group
//
// The update runs only at the version in If-Match: if the bot or the
// notifier changed the row since the client read it, the answer is 412 and
// nothing is written. Without If-Match it is 428.
func (s *Server) patchSubscription(w http.ResponseWriter, r *http.Request) {
	chatID, ok := parseChatID(w, r)
	if !ok {
		return
	}
	version, present := ifMatchVersion(r.Header.Get("If-Match"))
	if !present {
		writeError(w, http.StatusPreconditionRequired, `If-Match with the subscription's ETag is required`)
		return
	}
	var req struct {
		Group optionalString `json:"group"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeRequestError(w, err)
		return
	}
	if !req.Group.Set {
		writeRequestError(w, unprocessable("group is required: a group such as 2.1, or null"))
		return
	}
	group, err := readGroup(req.Group)
	if err != nil {
		writeRequestError(w, err)
		return
	}

	u, err := s.store.UpdateGroup(r.Context(), chatID, version, group)
	if errors.Is(err, store.ErrConflict) {
		// 0 rows: either the version moved on or the row is gone.
		_, exists, err := s.store.User(r.Context(), chatID)
		switch {
		case err != nil:
			s.internalError(w, r, err)
		case !exists:
			writeError(w, http.StatusNotFound, "chat %d is not subscribed", chatID)
		default:
			writeError(w, http.StatusPreconditionFailed, "the subscription changed: get it again for its current ETag")
		}
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	w.Header().Set("ETag", versionETag(u.Version))
	writeJSON(w, http.StatusOK, newSubscriptionJSON(u))
}

// deleteSubscription serves DELETE /subscriptions/{chat_id}: 204, or 404
// when the chat is not subscribed.
func (s *Server) deleteSubscription(w http.ResponseWriter, r *http.Request) {
	chatID, ok := parseChatID(w, r)
	if !ok {
		return
	}
	removed, err := s.store.Remove(r.Context(), chatID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if !removed {
		writeError(w, http.StatusNotFound, "chat %d is not subscribed", chatID)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
