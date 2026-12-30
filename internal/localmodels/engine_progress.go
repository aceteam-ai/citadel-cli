package localmodels

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
)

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
