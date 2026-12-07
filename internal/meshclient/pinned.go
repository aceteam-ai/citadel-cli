package meshclient

import (
	"bytes"
	"io"
	"net/http"

	"github.com/aceteam-ai/citadel-cli/internal/modelpin"
)

// NewPinnedHandler wraps next (the forwarding Handler) for a lane whose target
// peer, and optionally model, are fixed in node config. The target header is
// always overwritten with the lane's value, whatever the request sent. When a
// model is pinned, a request must name exactly that model: a different, missing,
// duplicated or non-string model is refused before anything is resolved or sent.
func NewPinnedHandler(next http.Handler, target, model string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(TargetHeader)
		r.Header.Set(TargetHeader, target)
		if model != "" && r.Method == http.MethodPost && allowedPaths[r.URL.Path] {
			body, err := readBody(w, r)
			if err != nil {
				writeErr(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large or unreadable")
				return
			}
			if got, ok := requestModel(body); !ok || got != model {
				writeErr(w, http.StatusForbidden, "model_not_permitted", "this endpoint serves one fixed model; name it exactly in \"model\"")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		}
		next.ServeHTTP(w, r)
	})
}

// requestModel is the shared strict reader of a request's "model".
func requestModel(body []byte) (string, bool) { return modelpin.Requested(body) }
