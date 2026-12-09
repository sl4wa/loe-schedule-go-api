package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// errorBody is the one shape of every error the API answers with:
//
//	{"error": "subscription not found"}
type errorBody struct {
	Error string `json:"error"`
}

// writeJSON writes v as the response with status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		// Only a programming error (an unsupported type) gets here.
		status, data = http.StatusInternalServerError, []byte(`{"error":"encode response"}`)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(data)+1))
	w.WriteHeader(status)
	w.Write(append(data, '\n'))
}

// writeError writes the JSON error body with status.
func writeError(w http.ResponseWriter, status int, format string, args ...any) {
	writeJSON(w, status, errorBody{Error: fmt.Sprintf(format, args...)})
}

// maxBodyBytes bounds a request body: both bodies are a few dozen bytes.
const maxBodyBytes = 4 << 10

// requestError is a body that cannot be used, with the status to answer.
type requestError struct {
	status int
	msg    string
}

func (e *requestError) Error() string { return e.msg }

func badRequest(format string, args ...any) error {
	return &requestError{http.StatusBadRequest, fmt.Sprintf(format, args...)}
}

func unprocessable(format string, args ...any) error {
	return &requestError{http.StatusUnprocessableEntity, fmt.Sprintf(format, args...)}
}

// writeRequestError answers a decode or validation error.
func writeRequestError(w http.ResponseWriter, err error) {
	var re *requestError
	if errors.As(err, &re) {
		writeError(w, re.status, "%s", re.msg)
		return
	}
	writeError(w, http.StatusBadRequest, "%s", err)
}

// decodeJSON reads the request body as one JSON object into dst.
//
// It is 400 when the body is not that object: not JSON, a field that does
// not exist or has the wrong type, more than one value. 413 when it is
// larger than maxBodyBytes, 415 for another Content-Type. A well-formed body
// whose values are wrong (a required field missing, a group that is not a
// group) is the caller's 422.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil || mt != "application/json" {
			return &requestError{http.StatusUnsupportedMediaType, "Content-Type must be application/json"}
		}
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	err := dec.Decode(dst)
	if err == nil {
		// One value only: {"a":1}{"b":2} is not a body.
		if dec.Decode(&struct{}{}) != io.EOF {
			return badRequest("body must hold a single JSON object")
		}
		return nil
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return &requestError{http.StatusRequestEntityTooLarge, fmt.Sprintf("body is larger than %d bytes", tooLarge.Limit)}
	case errors.Is(err, io.EOF):
		return badRequest("body is empty")
	case errors.Is(err, io.ErrUnexpectedEOF):
		return badRequest("body is not valid JSON: unexpected end")
	case errors.As(err, &syntaxErr):
		return badRequest("body is not valid JSON at byte %d: %v", syntaxErr.Offset, err)
	case errors.As(err, &typeErr):
		if typeErr.Field != "" {
			return badRequest("field %q must be %s", typeErr.Field, typeErr.Type)
		}
		return badRequest("body must be a JSON object")
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		// DisallowUnknownFields has no error type of its own.
		return badRequest("unknown field %s", strings.TrimPrefix(err.Error(), "json: unknown field "))
	default:
		return badRequest("read body: %v", err)
	}
}

// optionalString is a JSON field that may be absent, null or a string; the
// standard decoder makes absent and null the same nil pointer.
type optionalString struct {
	Set   bool    // the field was present, null included
	Value *string // nil for null
}

func (o *optionalString) UnmarshalJSON(data []byte) error {
	o.Set = true
	if string(data) == "null" {
		o.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	o.Value = &s
	return nil
}

// contentETag is a strong ETag of data: equal bytes, equal tag.
func contentETag(data string) string {
	sum := sha256.Sum256([]byte(data))
	return `"` + base64.RawURLEncoding.EncodeToString(sum[:18]) + `"`
}

// versionETag is the ETag of a subscription at version.
func versionETag(version int) string {
	return `"` + strconv.Itoa(version) + `"`
}

// noneMatch reports whether an If-None-Match header lists etag or is "*".
// It compares weakly (RFC 9110 13.1.2): W/"x" matches "x".
func noneMatch(header, etag string) bool {
	for tag := range strings.SplitSeq(header, ",") {
		tag = strings.TrimSpace(tag)
		if tag == "*" || strings.TrimPrefix(tag, "W/") == etag {
			return true
		}
	}
	return false
}

// ifMatchVersion reads the version an If-Match header names. present is
// false without the header or for "*", which names no version. A header
// that is not one strong ETag of a version gives version 0, which no
// subscription has (CHECK version > 0), so the update matches nothing and
// the answer is 412, as for a stale version.
func ifMatchVersion(header string) (version int, present bool) {
	header = strings.TrimSpace(header)
	if header == "" || header == "*" {
		return 0, false
	}
	if len(header) < 3 || header[0] != '"' || header[len(header)-1] != '"' {
		return 0, true
	}
	v, err := strconv.Atoi(header[1 : len(header)-1])
	if err != nil || v <= 0 {
		return 0, true
	}
	return v, true
}
