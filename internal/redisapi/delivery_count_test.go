package redisapi

import (
	"encoding/json"
	"testing"
)

func TestDeliveryAttempts(t *testing.T) {
	cases := map[string]int{
		``:              0,
		`null`:          0,
		`0`:             0,
		`-1`:            0,
		`1.5`:           0,
		`"x"`:           0,
		`true`:          0,
		`{}`:            0,
		`1e3`:           0,
		`2000000000000`: 0,
		`1`:             1,
		`2`:             2,
		`"3"`:           3,
	}
	for raw, want := range cases {
		if got := deliveryAttempts(json.RawMessage(raw)); got != want {
			t.Errorf("deliveryAttempts(%q) = %d, want %d", raw, got, want)
		}
	}
}

// A malformed count never fails the consume response; it only reads as unknown.
func TestStreamMessageDeliveryCountParsing(t *testing.T) {
	for raw, want := range map[string]int{
		`{"id":"1-0","deliveryCount":4,"data":{"jobId":"j","type":"T","payload":"{}"}}`:      4,
		`{"id":"1-0","data":{"jobId":"j","type":"T","payload":"{}"}}`:                        0,
		`{"id":"1-0","deliveryCount":[1],"data":{"jobId":"j","type":"T","payload":"{}"}}`:    0,
		`{"id":"1-0","deliveryCount":"lots","data":{"jobId":"j","type":"T","payload":"{}"}}`: 0,
	} {
		var msg StreamMessage
		if err := json.Unmarshal([]byte(raw), &msg); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		job, err := ParseStreamMessage(msg)
		if err != nil {
			t.Fatal(err)
		}
		if job.DeliveryAttempts != want {
			t.Errorf("%s: attempts %d, want %d", raw, job.DeliveryAttempts, want)
		}
	}
}
