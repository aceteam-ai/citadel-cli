package redisapi

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// maxDeliveryAttempts bounds a reported delivery count so it always fits an
// int on every platform. Any real count is far below it.
const maxDeliveryAttempts = 1 << 30

// deliveryAttempts maps the proxy's optional per-message deliveryCount to an
// attempt number (#1525). Absent, null, non-integer, non-positive or
// out-of-range values all yield 0 ("unknown"). That is fail-open by design: a
// proxy that omits or garbles the field keeps the pre-#1525 behavior, where
// the node cannot tell a redelivery apart and relies on the backend never
// redelivering a MEETING_JOIN. Refusing on a missing count would refuse every
// job from an older proxy.
func deliveryAttempts(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var n json.Number
	if dec.Decode(&n) != nil {
		return 0
	}
	v, err := strconv.ParseInt(n.String(), 10, 64)
	if err != nil || v < 1 || v > maxDeliveryAttempts {
		return 0
	}
	return int(v)
}
