package channels

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	orierrors "ori/internal/errors"
)

// postMessage only acknowledges a send after the platform accepts the request.
func postMessage(ctx context.Context, endpoint, authorization string, payload map[string]string) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("invalid channel endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("channel delivery failed")
	}
	defer resp.Body.Close()
	status := resp.StatusCode
	if status >= 200 && status < 300 {
		return nil
	}
	switch status {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly, http.StatusTooManyRequests:
		// These client errors can succeed after a delay.
	default:
		if status >= 400 && status < 500 {
			return orierrors.New(orierrors.CategoryChannel, orierrors.SeverityError, orierrors.CodeDeliveryRejected, fmt.Sprintf("channel rejected message (HTTP %d)", status))
		}
	}
	return fmt.Errorf("channel delivery failed (HTTP %d)", status)
}
