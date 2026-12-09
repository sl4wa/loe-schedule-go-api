package httpbody

import (
	"bytes"
	"io"
	"testing"
	"testing/iotest"
)

func TestReadLimit(t *testing.T) {
	data := make([]byte, limit+2)
	if got, err := Read(bytes.NewReader(data[:limit])); err != nil || len(got) != limit {
		t.Fatalf("at limit: read %d bytes, error %v", len(got), err)
	}
	r := bytes.NewReader(data)
	if got, err := Read(r); err == nil || got != nil || r.Len() != 1 {
		t.Errorf("over limit: got %d bytes, error %v, unread %d", len(got), err, r.Len())
	}
}

func TestReadError(t *testing.T) {
	if _, err := Read(iotest.ErrReader(io.ErrUnexpectedEOF)); err != io.ErrUnexpectedEOF {
		t.Errorf("read error = %v", err)
	}
}
