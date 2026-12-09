package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"

	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
	"github.com/sl4wa/loe-schedule-go-api/internal/store"
)

// A null group means all groups. The ETag carries the version.
type subscriptionJSON struct {
	ChatID int64   `json:"chat_id"`
	Group  *string `json:"group"`
}

func newSubscriptionJSON(u store.User) subscriptionJSON {
	result := subscriptionJSON{ChatID: u.ChatID}
	if u.Group != "" {
		result.Group = &u.Group
	}
	return result
}

// Telegram group chats have negative IDs.
func parseChatID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("chat_id"), 10, 64)
	if err != nil || id == 0 {
		writeError(w, http.StatusBadRequest, "chat_id must be a non-zero integer")
		return 0, false
	}
	return id, true
}

const maxBodyBytes = 4 << 10

func readGroup(w http.ResponseWriter, r *http.Request) (string, bool) {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil || mt != "application/json" {
			writeError(w, http.StatusUnsupportedMediaType, "expected application/json")
			return "", false
		}
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		writeError(w, http.StatusRequestEntityTooLarge, "body exceeds %d bytes", maxBodyBytes)
		return "", false
	}
	var fields map[string]*string
	if err != nil || json.Unmarshal(data, &fields) != nil || fields == nil {
		writeError(w, http.StatusBadRequest, "expected a JSON object with a string or null group")
		return "", false
	}
	for key := range fields {
		if key != "group" {
			writeError(w, http.StatusBadRequest, "unknown field %q", key)
			return "", false
		}
	}
	group, present := fields["group"]
	if !present && r.Method == http.MethodPatch {
		writeError(w, http.StatusUnprocessableEntity, "group is required")
		return "", false
	}
	if group == nil {
		return "", true
	}
	if !schedule.ValidGroupName(*group) {
		writeError(w, http.StatusUnprocessableEntity, "group must look like 2.1 or be null")
		return "", false
	}
	return *group, true
}

// A delayed retry must preserve a group chosen through the bot or PATCH.
func (s *Server) putSubscription(w http.ResponseWriter, r *http.Request) {
	chatID, ok := parseChatID(w, r)
	if !ok {
		return
	}
	group, ok := readGroup(w, r)
	if !ok {
		return
	}
	created, err := s.store.Subscribe(r.Context(), chatID, group)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if created {
		w.Header().Set("Location", "/subscriptions/"+strconv.FormatInt(chatID, 10))
		w.Header().Set("ETag", versionETag(1))
		writeJSON(w, http.StatusCreated, newSubscriptionJSON(store.User{ChatID: chatID, Group: group}))
		return
	}
	u, exists, err := s.store.User(r.Context(), chatID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if !exists || u.Group != group {
		writeError(w, http.StatusConflict, "subscription changed")
		return
	}
	w.Header().Set("ETag", versionETag(u.Version))
	writeJSON(w, http.StatusOK, newSubscriptionJSON(u))
}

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
	group, ok := readGroup(w, r)
	if !ok {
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
