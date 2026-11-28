package channels

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSendRequiresPlatformAcceptance(t *testing.T) {
	for _, status := range []int{200, 401, 429} {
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
	}
}
