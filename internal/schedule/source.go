package schedule

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/sl4wa/loe-schedule-go-api/internal/httpbody"
)

var (
	// ErrNotModified is returned when the server answers 304 to the ETag.
	ErrNotModified = errors.New("schedule not modified")
	// ErrStatus is returned for any other status than 200 or 304.
	ErrStatus = errors.New("unexpected HTTP status")
)

// Response is a fetched schedule API body and its ETag (empty when the
// server sent none).
type Response struct {
	Body []byte
	ETag string
}

// HTTPSource fetches the schedule API. Client should have a timeout.
type HTTPSource struct {
	URL    string
	Client *http.Client
}

// Fetch GETs the schedule. With a non-empty etag it sends If-None-Match and
// returns ErrNotModified on 304.
func (s HTTPSource) Fetch(ctx context.Context, etag string) (Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
	if err != nil {
		return Response{}, fmt.Errorf("schedule request: %w", err)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return Response{}, fmt.Errorf("fetch schedule: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotModified:
		return Response{}, ErrNotModified
	default:
		return Response{}, fmt.Errorf("fetch schedule: %w %d", ErrStatus, resp.StatusCode)
	}
	body, err := httpbody.Read(resp.Body)
	if err != nil {
		return Response{}, fmt.Errorf("read schedule: %w", err)
	}
	return Response{Body: body, ETag: resp.Header.Get("ETag")}, nil
}
