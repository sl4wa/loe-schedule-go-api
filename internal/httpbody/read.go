// Package httpbody bounds the JSON responses read by external API clients.
package httpbody

import (
	"fmt"
	"io"
)

// limit applies after decompression, even for responses without Content-Length.
const limit = 16 << 20

// Read rejects oversized responses instead of returning truncated JSON.
func Read(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return data, nil
}
