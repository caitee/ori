package channels

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	orierrors "ori/internal/errors"
)

func TestSendRequiresPlatformAcceptance(t *testing.T) {
	for _, status := range []int{200, 400, 401, 403, 404, 408, 409, 425, 429, 503} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Content string }
			if r.Method != "POST" || r.Header.Get("Authorization") != "Bot test" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Content != "hello" {
				t.Errorf("invalid channel request")
			}
			w.WriteHeader(status)
		}))
		err := postMessage(t.Context(), server.URL, "Bot test", map[string]string{"content": "hello"})
		server.Close()
		if (err == nil) != (status == 200) {
			t.Errorf("HTTP %d returned %v", status, err)
		}
		permanent := status == 400 || status == 401 || status == 403 || status == 404
		if got := orierrors.IsDeliveryRejected(err); got != permanent {
			t.Errorf("HTTP %d classified as permanent: %v", status, got)
		}

	}
}
