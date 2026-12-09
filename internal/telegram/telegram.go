// Package telegram sends messages and reads updates and profiles through the Bot API.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/httpbody"
)

var (
	// ErrForbidden means the user blocked the bot or was deactivated: the
	// chat will never accept messages again.
	ErrForbidden = errors.New("forbidden")
	// ErrRejected means Telegram refused the request for this chat only
	// (HTTP 400, for example chat not found).
	ErrRejected = errors.New("rejected")
)

// APIError is a request Telegram did not accept. It wraps ErrForbidden or
// ErrRejected when the failure is one of those; any other failure (rate
// limits, Telegram outages) wraps nothing and may succeed later.
type APIError struct {
	Method      string
	Status      int
	Description string
	// RetryAfter is how long Telegram asks to wait before the next request
	// (parameters.retry_after, sent with HTTP 429); 0 when it did not say.
	RetryAfter time.Duration
	kind       error
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("telegram %s: HTTP %d", e.Method, e.Status)
	if e.Description != "" {
		msg += ": " + e.Description
	}
	return msg
}

func (e *APIError) Unwrap() error { return e.kind }

const (
	DefaultSendTimeout = 20 * time.Second
	DefaultPollTimeout = time.Minute
	DefaultPollMaxTime = 75 * time.Second
)

// Options configures a Client. Zero values take the defaults.
type Options struct {
	BaseURL     string        // default https://api.telegram.org
	SendTimeout time.Duration // per sendMessage, sendPhoto, getChat call; default 20s
	PollTimeout time.Duration // the long-poll timeout Telegram waits; default 60s
	PollMaxTime time.Duration // the whole getUpdates call; default 75s
}

// Client calls the Bot API with one bot token. It is safe for concurrent use.
type Client struct {
	token string
	opts  Options
	http  *http.Client
}

// New returns a client for token.
func New(token string, opts Options) *Client {
	if opts.BaseURL == "" {
		opts.BaseURL = "https://api.telegram.org"
	}
	if opts.SendTimeout <= 0 {
		opts.SendTimeout = DefaultSendTimeout
	}
	if opts.PollTimeout <= 0 {
		opts.PollTimeout = DefaultPollTimeout
	}
	if opts.PollMaxTime <= 0 {
		opts.PollMaxTime = DefaultPollMaxTime
	}
	return &Client{
		token: token,
		opts:  opts,
		// Each call also has its own deadline; this caps any call that
		// would somehow outlive it.
		http: &http.Client{Timeout: max(opts.SendTimeout, opts.PollMaxTime)},
	}
}

// Chat is a Telegram chat as getChat and updates describe it.
type Chat struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

// Message is the part of an incoming message the bot reads. Text is nil for
// messages without text, such as photos.
type Message struct {
	Chat *Chat   `json:"chat"`
	Text *string `json:"text"`
}

// Update is one incoming update; Message is nil for other kinds, such as
// edited messages.
type Update struct {
	ID      int64    `json:"update_id"`
	Message *Message `json:"message"`
}

// Photo is a photo to send: a file_id Telegram returned for an earlier
// upload, or the PNG bytes to upload.
type Photo struct {
	FileID string
	Name   string
	Data   []byte
}

// GetUpdates long-polls for updates from offset (0 for none).
func (c *Client) GetUpdates(ctx context.Context, offset int64) ([]Update, error) {
	q := url.Values{"timeout": {strconv.Itoa(int(c.opts.PollTimeout / time.Second))}}
	if offset != 0 {
		q.Set("offset", strconv.FormatInt(offset, 10))
	}
	var updates []Update
	err := c.call(ctx, "getUpdates", c.opts.PollMaxTime, func(u string) (*http.Request, error) {
		return http.NewRequest(http.MethodGet, u+"?"+q.Encode(), nil)
	}, &updates)
	return updates, err
}

// SendMessage sends text to a chat, as HTML without link previews when html
// is set.
func (c *Client) SendMessage(ctx context.Context, chatID int64, text string, html bool) error {
	form := url.Values{"chat_id": {strconv.FormatInt(chatID, 10)}, "text": {text}}
	if html {
		form.Set("parse_mode", "HTML")
		form.Set("disable_web_page_preview", "true")
	}
	return c.call(ctx, "sendMessage", c.opts.SendTimeout, func(u string) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodPost, u, strings.NewReader(form.Encode()))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return req, err
	}, nil)
}

// SendPhoto returns the largest image's file_id for reuse without another upload.
func (c *Client) SendPhoto(ctx context.Context, chatID int64, photo Photo, caption string) (string, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	fields := [][2]string{
		{"chat_id", strconv.FormatInt(chatID, 10)},
		{"caption", caption},
		{"parse_mode", "HTML"},
		{"show_caption_above_media", "true"},
	}
	if photo.FileID != "" {
		fields = append(fields, [2]string{"photo", photo.FileID})
	}
	for _, f := range fields {
		if err := w.WriteField(f[0], f[1]); err != nil {
			return "", fmt.Errorf("telegram sendPhoto: %w", err)
		}
	}
	if photo.FileID == "" {
		part, err := w.CreateFormFile("photo", photo.Name)
		if err != nil {
			return "", fmt.Errorf("telegram sendPhoto: %w", err)
		}
		if _, err := part.Write(photo.Data); err != nil {
			return "", fmt.Errorf("telegram sendPhoto: %w", err)
		}
	}
	if err := w.Close(); err != nil {
		return "", fmt.Errorf("telegram sendPhoto: %w", err)
	}

	var sent struct {
		Photo []struct {
			FileID string `json:"file_id"`
		} `json:"photo"`
	}
	err := c.call(ctx, "sendPhoto", c.opts.SendTimeout, func(u string) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(body.Bytes()))
		if err == nil {
			req.Header.Set("Content-Type", w.FormDataContentType())
		}
		return req, err
	}, &sent)
	if err != nil {
		return "", err
	}
	if n := len(sent.Photo); n > 0 {
		return sent.Photo[n-1].FileID, nil
	}
	return "", nil
}

// GetChat returns a chat's profile.
func (c *Client) GetChat(ctx context.Context, chatID int64) (Chat, error) {
	form := url.Values{"chat_id": {strconv.FormatInt(chatID, 10)}}
	var chat Chat
	err := c.call(ctx, "getChat", c.opts.SendTimeout, func(u string) (*http.Request, error) {
		req, err := http.NewRequest(http.MethodPost, u, strings.NewReader(form.Encode()))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return req, err
	}, &chat)
	return chat, err
}

// call makes one API request built by newReq for the method URL and decodes
// the response's result into result (unless nil).
func (c *Client) call(ctx context.Context, method string, timeout time.Duration,
	newReq func(url string) (*http.Request, error), result any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := newReq(c.opts.BaseURL + "/bot" + c.token + "/" + method)
	if err != nil {
		return fmt.Errorf("telegram %s: %w", method, c.redact(err))
	}
	resp, err := c.http.Do(req.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("telegram %s: %w", method, c.redact(err))
	}
	defer resp.Body.Close()
	data, err := httpbody.Read(resp.Body)
	if err != nil {
		return fmt.Errorf("telegram %s: read response: %w", method, err)
	}

	var reply struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	decodeErr := json.Unmarshal(data, &reply)
	if resp.StatusCode == http.StatusOK && decodeErr == nil && reply.OK {
		if result == nil {
			return nil
		}
		if err := json.Unmarshal(reply.Result, result); err != nil {
			return fmt.Errorf("telegram %s: decode result: %w", method, err)
		}
		return nil
	}

	apiErr := &APIError{
		Method: method, Status: resp.StatusCode, Description: reply.Description,
		RetryAfter: time.Duration(reply.Parameters.RetryAfter) * time.Second,
	}
	switch {
	case resp.StatusCode == http.StatusForbidden ||
		(!reply.OK && strings.HasPrefix(strings.ToLower(reply.Description), "forbidden")):
		apiErr.kind = ErrForbidden
	case resp.StatusCode == http.StatusBadRequest:
		apiErr.kind = ErrRejected
	}
	return apiErr
}

// Transport errors may include the bot token in the request URL.
func (c *Client) redact(err error) error {
	if uerr, ok := errors.AsType[*url.Error](err); ok {
		uerr.URL = strings.ReplaceAll(uerr.URL, c.token, "<token>")
	}
	return err
}
