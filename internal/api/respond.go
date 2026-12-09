package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

type errorBody struct {
	Error string `json:"error"`
}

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

func writeError(w http.ResponseWriter, status int, format string, args ...any) {
	writeJSON(w, status, errorBody{Error: fmt.Sprintf(format, args...)})
}

func contentETag(data string) string {
	sum := sha256.Sum256([]byte(data))
	return `"` + base64.RawURLEncoding.EncodeToString(sum[:18]) + `"`
}

func versionETag(version int) string {
	return `"` + strconv.Itoa(version) + `"`
}

// If-None-Match uses weak comparison, so W/"x" matches "x".
func noneMatch(header, etag string) bool {
	for tag := range strings.SplitSeq(header, ",") {
		tag = strings.TrimSpace(tag)
		if tag == "*" || strings.TrimPrefix(tag, "W/") == etag {
			return true
		}
	}
	return false
}

// Missing or wildcard If-Match requires a version. Invalid tags match no row.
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
