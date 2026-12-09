package seatquota

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const quotaEnvelopePayload = `{"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300,"resetsAt":2000000000},"secondary":{"usedPercent":75,"windowDurationMins":10080,"resetsAt":2000000000}},"rateLimitResetCredits":{"availableCount":2}}`

func quotaExchange(t *testing.T) *CodexQuotaRead {
	t.Helper()
	x, err := NewCodexQuotaRead("fixture-seat", "quota-1")
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func TestCodexQuotaEnvelopeFixedReadAndOwnedProjection(t *testing.T) {
	x := quotaExchange(t)
	request, err := x.Request()
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"id":"quota-1","method":"account/rateLimits/read","params":{"excludeResetCreditDetails":true,"supportsLunaReserve":false}}`
	if string(request) != want {
		t.Fatal("request is not the fixed count-only read")
	}
	copyOfExchange := *x
	if raw, err := copyOfExchange.Request(); raw != nil || err != ErrInput {
		t.Fatal("copy detached single-use state")
	}
	request[0] = '!'
	if raw, err := x.Request(); raw != nil || !errors.Is(err, ErrInput) {
		t.Fatal("duplicate request accepted")
	}
	at := time.Unix(1900000000, 0).UTC()
	rows, err := x.Complete([]byte(`{"id":"quota-1","result":`+quotaEnvelopePayload+`}`), at)
	if err != nil || len(rows) != 2 {
		t.Fatal("matching response refused", err)
	}
	if rows[0].SeatRef != "fixture-seat" || rows[0].Source != VendorRead || *rows[0].UsedPercent != 25 || rows[1].Window != "seven_day" || !rows[0].ObservedAt.Equal(at) || *rows[0].ResetCreditsAvailable != 2 {
		t.Fatal("read projection lost correlation metadata")
	}
	if again, err := x.Complete([]byte(`{"id":"quota-1","result":{}}`), at); again != nil || !errors.Is(err, ErrInput) {
		t.Fatal("replayed response accepted")
	}
	push, err := CodexQuotaPush([]byte(`{"method":"account/rateLimits/updated","params":`+quotaEnvelopePayload+`}`), "fixture-seat", at)
	if err != nil || len(push) != 2 || push[0].Source != VendorPush {
		t.Fatal("push did not normalize")
	}
	*rows[0].UsedPercent = 99
	if *push[0].UsedPercent != 25 {
		t.Fatal("separate projections share mutable fields")
	}
}

func TestCodexQuotaEnvelopeRefusesAmbiguousOrUnmatchedReplies(t *testing.T) {
	for _, raw := range []string{
		`{}`, `null`, `[]`, `{"id":"other","result":{}}`, `{"id":1,"result":{}}`,
		`{"id":"quota-1","result":null}`, `{"id":"quota-1","result":[]}`,
		`{"id":"quota-1","result":{},"id":"quota-1"}`,
		`{"id":"quota-1","result":{},"error":null}`,
		`{"id":"quota-1","error":{"message":"sensitive-marker"}}`,
		`{"id":"quota-1","result":{},"method":"account/rateLimits/read"}`,
		`{"id":"quota-1","result":{},"params":{}}`,
		`{"id":"quota-1","result":{},"jsonrpc":"1.0"}`,
		`{"id":"quota-1","result":{},"extra":"sensitive-marker"}`,
		`{"id":"quota-1","result":{}} {}`,
		strings.Repeat(" ", MaxInputBytes) + `{}`,
		`{"id":"quota-1","result":{"unused":{"x":1,"x":2}}}`,
		string([]byte{0xff}),
	} {
		x := quotaExchange(t)
		_, _ = x.Request()
		if rows, err := x.Complete([]byte(raw), time.Unix(1900000000, 0)); rows != nil || err != ErrInput {
			t.Fatal("invalid response returned data or diagnostics")
		}
		if rows, err := x.Complete([]byte(`{"id":"quota-1","result":{}}`), time.Unix(1900000000, 0)); rows != nil || err != ErrInput {
			t.Fatal("failed exchange was reused")
		}
	}
}

func TestCodexQuotaEnvelopeOptionalDetailDoesNotDiscardKnownWindows(t *testing.T) {
	x := quotaExchange(t)
	_, _ = x.Request()
	payload := strings.Replace(quotaEnvelopePayload, `{"availableCount":2}`, `"malformed sensitive-marker"`, 1)
	rows, err := x.Complete([]byte(`{"jsonrpc":"2.0","id":"quota-1","result":`+payload+`}`), time.Unix(1900000000, 0))
	if err != nil || len(rows) != 2 || rows[0].UsedPercent == nil || *rows[0].UsedPercent != 25 || rows[0].ResetCreditsAvailable != nil {
		t.Fatal("optional credit detail discarded a valid independent quota window")
	}
	if strings.Contains(fmt.Sprint(rows), "sensitive-marker") {
		t.Fatal("unprojected vendor detail escaped")
	}
}

func TestCodexQuotaEnvelopePushCannotBecomeReadOrAction(t *testing.T) {
	at := time.Unix(1900000000, 0)
	for _, method := range []string{"account/rateLimitResetCredit/consume", "account/sendAddCreditsNudgeEmail", "account/usage/read", "turn/start", "account/rateLimits/read", ""} {
		raw, _ := json.Marshal(map[string]any{"method": method, "params": map[string]any{}})
		if rows, err := CodexQuotaPush(raw, "fixture-seat", at); rows != nil || err != ErrInput {
			t.Fatal("non-push method accepted")
		}
	}
	for _, raw := range []string{
		`{"method":"account/rateLimits/updated","params":{},"id":"quota-1"}`,
		`{"method":"account/rateLimits/updated","params":{},"result":{}}`,
		`{"method":"account/rateLimits/updated","params":{},"error":null}`,
		`{"method":"account/rateLimits/updated","params":null}`,
		`{"method":"account/rateLimits/updated","params":{},"method":"turn/start"}`,
	} {
		if rows, err := CodexQuotaPush([]byte(raw), "fixture-seat", at); rows != nil || err != ErrInput {
			t.Fatal("ambiguous push accepted")
		}
	}
	rows, err := CodexQuotaPush([]byte(`{"jsonrpc":"2.0","method":"account/rateLimits/updated","params":{"rateLimits":"malformed optional block"}}`), "fixture-seat", at)
	if err != nil || len(rows) != 2 || rows[0].UsedPercent != nil || rows[0].Confidence != "unknown" {
		t.Fatal("malformed optional quota detail did not remain unknown")
	}
}

func TestCodexQuotaEnvelopeLifecycleAndRedactedDiagnostics(t *testing.T) {
	at := time.Unix(1900000000, 0)
	for _, pair := range [][2]string{{"", "quota-1"}, {"seat", ""}, {"seat", "sensitive/id"}, {"seat", strings.Repeat("x", 65)}} {
		if x, err := NewCodexQuotaRead(pair[0], pair[1]); x != nil || err != ErrInput {
			t.Fatal("invalid binding accepted")
		}
	}
	var zero CodexQuotaRead
	if raw, err := zero.Request(); raw != nil || err != ErrInput {
		t.Fatal("zero exchange emitted request")
	}
	var absent *CodexQuotaRead
	if raw, err := absent.Request(); raw != nil || err != ErrInput {
		t.Fatal("nil exchange emitted request")
	}
	x := quotaExchange(t)
	if rows, err := x.Complete([]byte(`{"id":"quota-1","result":{}}`), at); rows != nil || err != ErrInput {
		t.Fatal("unissued exchange accepted result")
	}
	x = quotaExchange(t)
	_, _ = x.Request()
	if rows, err := x.Complete([]byte(`{"id":"quota-1","result":{}}`), time.Time{}); rows != nil || err != ErrInput {
		t.Fatal("unknown receipt accepted")
	}
	if rows, err := CodexQuotaPush([]byte(`{"method":"account/rateLimits/updated","params":{}}`), "", at); rows != nil || err != ErrInput {
		t.Fatal("unknown seat accepted")
	}
	if strings.Contains(fmt.Sprintf("%v %#v", x, x), "fixture-seat") {
		t.Fatal("exchange diagnostics disclose binding")
	}
	encoded, _ := json.Marshal(x)
	if string(encoded) != "{}" {
		t.Fatal("exchange serialized binding")
	}
}

func TestCodexQuotaEnvelopeConcurrentSingleUse(t *testing.T) {
	x := quotaExchange(t)
	var requests, completions atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := x.Request(); err == nil {
				requests.Add(1)
			}
		}()
	}
	wg.Wait()
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := x.Complete([]byte(`{"id":"quota-1","result":{}}`), time.Unix(1900000000, 0)); err == nil {
				completions.Add(1)
			}
		}()
	}
	wg.Wait()
	if requests.Load() != 1 || completions.Load() != 1 {
		t.Fatal("exchange admitted repeated requests or responses")
	}
}
