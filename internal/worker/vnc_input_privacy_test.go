package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestWorkerJobRenderingOmitsVNCDesktopInput(t *testing.T) {
	const secret = "SYNTHETIC-VNC-TEXT-SECRET-2062"
	for _, tc := range []struct {
		name string
		job  Job
	}{
		{"type", Job{ID: "fixture", Type: JobTypeVNCType,
			Payload: map[string]any{"text": secret}, RawPayload: []byte(secret)}},
		{"actions", Job{ID: "fixture", Type: JobTypeVNCActions,
			Payload:    map[string]any{"actions": `[{"type":"type","text":"` + secret + `"}]`},
			RawPayload: []byte(secret)}},
		{"actions-non-string", Job{ID: "fixture", Type: JobTypeVNCActions,
			Payload:    map[string]any{"actions": []any{map[string]any{"type": "type", "text": secret}}},
			RawPayload: []byte(secret)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.job)
			if err != nil {
				t.Fatal(err)
			}
			for _, rendered := range []string{string(encoded), fmt.Sprintf("%v", tc.job), fmt.Sprintf("%+v", tc.job)} {
				if strings.Contains(rendered, secret) {
					t.Fatalf("worker job rendering retained desktop input: %q", rendered)
				}
			}
		})
	}
}

func TestVNCDesktopInputAckRemovesSourceEntry(t *testing.T) {
	raw, url := fileFetchDisposableRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	queue := "jobs:v1:privacy:node:vnc"
	source := NewRedisSource(RedisSourceConfig{URL: url, QueueName: queue, ConsumerGroup: "workers", BlockMs: 1, LogFn: func(string, string) {}})
	if err := source.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer source.Close()

	for _, tc := range []struct {
		kind    string
		payload string
	}{
		{JobTypeVNCType, `{"text":"SYNTHETIC-VNC-TEXT-SECRET-2062"}`},
		{JobTypeVNCActions, `{"actions":"[{\"type\":\"type\",\"text\":\"SYNTHETIC-VNC-TEXT-SECRET-2062\"}]"}`},
	} {
		id := enqueueTestJob(t, raw, queue, map[string]any{"jobId": "vnc", "type": tc.kind, "payload": tc.payload})
		job, err := source.Next(ctx)
		if err != nil || job == nil {
			t.Fatalf("fixture %s: %v", tc.kind, err)
		}
		if err := source.Ack(ctx, job); err != nil {
			t.Fatal(err)
		}
		rows, err := raw.XRange(ctx, queue, id, id).Result()
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 0 {
			t.Fatalf("acked %s entry was retained", tc.kind)
		}
	}
}
