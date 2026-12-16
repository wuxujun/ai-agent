package mcpclient

import (
	"io"
	"strings"
	"testing"
	"time"
)

// blockingReader returns its prefix, then blocks like a stream kept open.
type blockingReader struct {
	r       io.Reader
	release chan struct{}
}

func (b *blockingReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		<-b.release
	}
	return n, err
}

func TestReadSSEResponseReturnsBeforeStreamCloses(t *testing.T) {
	stream := "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n" +
		"data: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\"v\":\"  padded  \"}}\n\n"
	reader := &blockingReader{r: strings.NewReader(stream), release: make(chan struct{})}
	defer close(reader.release)

	done := make(chan []byte, 1)
	go func() {
		event, err := readSSEResponse(reader, 7)
		if err != nil {
			t.Errorf("readSSEResponse: %v", err)
		}
		done <- event
	}()
	select {
	case event := <-done:
		if !strings.Contains(string(event), `"id":7`) || !strings.Contains(string(event), "  padded  ") {
			t.Fatalf("event = %s", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("readSSEResponse waited for the stream to close")
	}
}

func TestReadSSEResponseNoMatch(t *testing.T) {
	if _, err := readSSEResponse(strings.NewReader("data: {\"jsonrpc\":\"2.0\",\"id\":1}\n\n"), 2); err == nil {
		t.Fatal("expected error when no event matches the request id")
	}
}
