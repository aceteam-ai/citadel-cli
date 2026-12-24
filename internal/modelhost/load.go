package modelhost

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// logTailBytes is how much of the engine log is kept to explain a failed load.
const logTailBytes = 64 << 10

// logTail keeps the end of one engine run's output.
type logTail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *logTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if extra := len(t.buf) - logTailBytes; extra > 0 {
		t.buf = append(t.buf[:0], t.buf[extra:]...)
	}
	return len(p), nil
}

// allocationFailures are the messages the pinned engine's loader and its CUDA,
// Vulkan and CPU backends print when a buffer does not fit. Compared lowercase.
var allocationFailures = [][]byte{
	[]byte("unable to allocate"),
	[]byte("failed to allocate"),
	[]byte("out of memory"),
	[]byte("outofdevicememory"),
	[]byte("outofhostmemory"),
	[]byte("bad_alloc"),
}

func (t *logTail) outOfMemory() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	lower := bytes.ToLower(t.buf)
	for _, message := range allocationFailures {
		if bytes.Contains(lower, message) {
			return true
		}
	}
	return false
}

// watchLoadProgress follows the engine's own load events until ctx ends. The
// engine serves them before the model is loaded, unlike every other route.
// Progress is informational: any failure only leaves it unknown.
func watchLoadProgress(ctx context.Context, port int, key string, report func(percent int)) {
	client := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	for ctx.Err() == nil {
		readLoadProgress(ctx, client, port, key, report)
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func readLoadProgress(ctx context.Context, client *http.Client, port int, key string, report func(int)) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://127.0.0.1:"+strconv.Itoa(port)+"/models/sse", nil)
	if err != nil {
		return
	}
	request.Header.Set("Authorization", "Bearer "+key)
	response, err := client.Do(request)
	if err != nil {
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return
	}
	lines := bufio.NewScanner(response.Body)
	for lines.Scan() {
		data, ok := bytes.CutPrefix(lines.Bytes(), []byte("data: "))
		if !ok {
			continue
		}
		var event struct {
			Data struct {
				Status   string `json:"status"`
				Progress struct {
					Value float64 `json:"value"`
				} `json:"progress"`
			} `json:"data"`
		}
		if json.Unmarshal(data, &event) != nil || event.Data.Status != "loading" {
			continue
		}
		if v := event.Data.Progress.Value; v >= 0 && v <= 1 {
			report(int(v * 100))
		}
	}
}
