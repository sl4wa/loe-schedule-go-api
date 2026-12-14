package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"

	"github.com/sl4wa/loe-schedule-go-api/internal/store"
)

// maxKeyLength bounds an Idempotency-Key, as the key column does.
const maxKeyLength = 255

// idempotent lets a client retry a POST safely: with an Idempotency-Key
// header, the first request runs and its answer is saved; a retry with the
// same key and body gets the saved answer, marked Idempotent-Replayed,
// without running again.
//
//	no key                       the request runs as usual
//	new key                      runs; a 2xx or 4xx answer is saved
//	same key, same body, done    the saved answer again
//	same key, same body, running 409: retry later
//	same key, other body         422: a key names one request
//
// A 5xx answer, or a panic, releases the key so a retry runs again.
func (s *Server) idempotent(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			next.ServeHTTP(w, r)
			return
		}
		if len(key) > maxKeyLength {
			writeError(w, http.StatusBadRequest, "Idempotency-Key must be at most %d bytes", maxKeyLength)
			return
		}

		// Hash the body as the handler will read it: no more than
		// maxBodyBytes+1, enough for the handler to answer 413. The handler
		// then reads the same bytes, followed by whatever is left.
		data, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
		if err != nil {
			writeError(w, http.StatusBadRequest, "read request body")
			return
		}
		r.Body = readCloser{io.MultiReader(bytes.NewReader(data), r.Body), r.Body}
		hash := sha256.Sum256(data)

		rec, claimed, err := s.store.ClaimKey(r.Context(), key, hash[:])
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		if !claimed {
			switch {
			case !bytes.Equal(rec.RequestHash, hash[:]):
				writeError(w, http.StatusUnprocessableEntity, "Idempotency-Key was already used with another request body")
			case rec.Response == nil:
				writeError(w, http.StatusConflict, "a request with this Idempotency-Key is still running")
			default:
				replay(w, *rec.Response)
			}
			return
		}

		// The answer is saved even when the client has gone away: a retry
		// must not run the request twice.
		ctx := context.WithoutCancel(r.Context())
		saved := false
		defer func() {
			if !saved {
				if err := s.store.ReleaseKey(ctx, key); err != nil {
					s.log.Error("release idempotency key", "err", err)
				}
			}
		}()

		rw := &recordingWriter{ResponseWriter: w}
		next.ServeHTTP(rw, r)
		if rw.status == 0 {
			rw.status = http.StatusOK
		}
		if rw.status >= 500 {
			return
		}
		h := rw.Header()
		resp := store.SavedResponse{
			Status: rw.status, Location: h.Get("Location"), ETag: h.Get("ETag"), Body: rw.body.Bytes(),
		}
		if err := s.store.SaveResponse(ctx, key, resp); err != nil {
			s.log.Error("save idempotent response", "err", err)
			return
		}
		saved = true
	})
}

// replay writes a saved answer. Every answer the API saves is JSON.
func replay(w http.ResponseWriter, r store.SavedResponse) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Idempotent-Replayed", "true")
	if r.Location != "" {
		h.Set("Location", r.Location)
	}
	if r.ETag != "" {
		h.Set("ETag", r.ETag)
	}
	w.WriteHeader(r.Status)
	w.Write(r.Body)
}

// recordingWriter passes the answer through and keeps a copy of its status
// and body.
type recordingWriter struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (w *recordingWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *recordingWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.body.Write(b)
	return w.ResponseWriter.Write(b)
}

func (w *recordingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// readCloser reads from one reader and closes another: the original body.
type readCloser struct {
	io.Reader
	io.Closer
}
