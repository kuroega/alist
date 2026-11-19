package net

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/pkg/http_range"
)

// trickleBody sends `burst` bytes every `every` until its data runs out, or
// blocks forever after the first burst when `every` is zero. Close unblocks it.
type trickleBody struct {
	data   []byte
	burst  int
	every  time.Duration
	sent   bool
	closed chan struct{}
	once   sync.Once
}

func newTrickleBody(data []byte, burst int, every time.Duration) *trickleBody {
	return &trickleBody{data: data, burst: burst, every: every, closed: make(chan struct{})}
}

func (b *trickleBody) Read(p []byte) (int, error) {
	if len(b.data) == 0 {
		return 0, io.EOF
	}
	if b.sent {
		var wait <-chan time.Time
		if b.every > 0 {
			wait = time.After(b.every)
		}
		select {
		case <-b.closed:
			return 0, fmt.Errorf("body closed")
		case <-wait:
		}
	}
	b.sent = true
	n := b.burst
	if n > len(b.data) {
		n = len(b.data)
	}
	if n > len(p) {
		n = len(p)
	}
	copy(p, b.data[:n])
	b.data = b.data[n:]
	return n, nil
}

func (b *trickleBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

type slowPartClient struct {
	mu       sync.Mutex
	data     []byte
	slow     func(start int64, attempt int) io.ReadCloser
	attempts map[int64]int
	ranges   []string
}

func (c *slowPartClient) request(_ context.Context, params *HttpRequestParams) (*http.Response, error) {
	start, fin := params.Range.Start, params.Range.Start+params.Range.Length
	if fin > int64(len(c.data)) {
		fin = int64(len(c.data))
	}
	c.mu.Lock()
	c.attempts[start]++
	attempt := c.attempts[start]
	c.ranges = append(c.ranges, fmt.Sprintf("%d-%d", start, fin-start))
	var body io.ReadCloser
	if c.slow != nil {
		body = c.slow(start, attempt)
	}
	c.mu.Unlock()

	if body == nil {
		body = io.NopCloser(bytes.NewReader(c.data[start:fin]))
	} else if tb, ok := body.(*trickleBody); ok {
		tb.data = c.data[start:fin]
	}
	header := http.Header{}
	header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, fin-1, len(c.data)))
	return &http.Response{StatusCode: http.StatusPartialContent, Body: body, Header: header, ContentLength: fin - start}, nil
}

func testData(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i % 251)
	}
	return data
}

func downloadAll(t *testing.T, client *slowPartClient, partSize int, configure func(*Downloader)) []byte {
	t.Helper()
	d := NewDownloader(func(d *Downloader) {
		d.Concurrency = 3
		d.PartSize = partSize
		d.HttpClient = client.request
		d.SlowPartWindow = 50 * time.Millisecond
		d.SlowPartMinBytes = 1024
		if configure != nil {
			configure(d)
		}
	})
	rc, err := d.Download(context.Background(), &HttpRequestParams{
		Range: http_range.Range{Start: 0, Length: int64(len(client.data))},
		Size:  int64(len(client.data)),
	})
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	defer rc.Close()
	type result struct {
		b   []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		b, err := io.ReadAll(rc)
		done <- result{b, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("read: %v", r.err)
		}
		return r.b
	case <-time.After(10 * time.Second):
		t.Fatal("download did not finish")
		return nil
	}
}

func TestDownloadReconnectsStalledPart(t *testing.T) {
	const partSize = 8 * 1024
	client := &slowPartClient{data: testData(4 * partSize), attempts: map[int64]int{}}
	// The second part's first connection sends 100 bytes and then hangs.
	client.slow = func(start int64, attempt int) io.ReadCloser {
		if start == partSize && attempt == 1 {
			return newTrickleBody(nil, 100, 0)
		}
		return nil
	}

	got := downloadAll(t, client, partSize, nil)
	if !bytes.Equal(got, client.data) {
		t.Fatal("downloaded data does not match source")
	}
	// The retry resumes after the 100 bytes already received.
	resumed := fmt.Sprintf("%d-%d", partSize+100, partSize-100)
	found := false
	for _, r := range client.ranges {
		if r == resumed {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a resumed request for range %s, got %v", resumed, client.ranges)
	}
}

func TestDownloadStalledPartDoesNotUseErrorRetries(t *testing.T) {
	const partSize = 8 * 1024
	client := &slowPartClient{data: testData(2 * partSize), attempts: map[int64]int{}}
	// Hang on the first three connections of the second part (each resumes at
	// a new offset). With PartBodyMaxRetries=1 an error-retry budget would be
	// exhausted.
	hung := 0
	client.slow = func(start int64, attempt int) io.ReadCloser {
		if start >= partSize && hung < 3 {
			hung++
			return newTrickleBody(nil, 10, 0)
		}
		return nil
	}

	got := downloadAll(t, client, partSize, func(d *Downloader) { d.PartBodyMaxRetries = 1 })
	if !bytes.Equal(got, client.data) {
		t.Fatal("downloaded data does not match source")
	}
}

func TestDownloadSlowPartFinishesAfterReconnectBudget(t *testing.T) {
	const partSize = 4 * 1024
	client := &slowPartClient{data: testData(2 * partSize), attempts: map[int64]int{}}
	// Every connection to the second part is slow (256 B per 30 ms, under the
	// 1 KB per 50 ms floor), so the guard gives up and lets it trickle.
	client.slow = func(start int64, attempt int) io.ReadCloser {
		if start >= partSize {
			return newTrickleBody(nil, 256, 30*time.Millisecond)
		}
		return nil
	}

	got := downloadAll(t, client, partSize, func(d *Downloader) { d.SlowPartMaxRetries = 2 })
	if !bytes.Equal(got, client.data) {
		t.Fatal("downloaded data does not match source")
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	slowRequests := 0
	for start, n := range client.attempts {
		if start >= partSize {
			slowRequests += n
		}
	}
	// One initial request plus two reconnects, then it is left to finish.
	if slowRequests != 3 {
		t.Fatalf("expected 3 requests for the slow part, got %d (%v)", slowRequests, client.ranges)
	}
}

func TestDownloadHealthyPartsAreNotReconnected(t *testing.T) {
	const partSize = 8 * 1024
	client := &slowPartClient{data: testData(5 * partSize), attempts: map[int64]int{}}
	got := downloadAll(t, client, partSize, nil)
	if !bytes.Equal(got, client.data) {
		t.Fatal("downloaded data does not match source")
	}
	if len(client.ranges) != 5 {
		t.Fatalf("expected one request per part, got %v", client.ranges)
	}
}
