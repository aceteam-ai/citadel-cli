package cmd

import "testing"

func TestParseWorkerQueues(t *testing.T) {
	queues, ok := parseWorkerQueues([]byte(`{"worker":{"queues":["jobs:v1:cpu-general","jobs:v1:gpu-general"]}}`))
	if !ok || len(queues) != 2 || queues[1] != "jobs:v1:gpu-general" {
		t.Fatalf("live queues = %v, reported=%t", queues, ok)
	}
	for _, body := range []string{`{}`, `{"worker":{}}`, `{"worker":{"queues":null}}`, `not json`} {
		if _, ok := parseWorkerQueues([]byte(body)); ok {
			t.Fatalf("accepted missing queue report: %q", body)
		}
	}
}
