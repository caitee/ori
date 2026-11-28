package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	orierrors "ori/internal/errors"
)

// apiError is the provider's structured HTTP or SSE error payload.
type apiError struct{ Code, Type, Message string }

func (e *apiError) Error() string { return e.Message }

func classifyProviderError(err error, provider, api string, credentials bool) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}

	metadata := map[string]any{"provider": provider, "api": api}
	code := orierrors.CodeProviderRequestFailed
	recoverable := true
	message := err.Error()
	var remote *apiError
	var status *httpModelError
	if errors.As(err, &status) {
		metadata["http_status"] = status.status
		recoverable = status.status >= 500 || status.status == http.StatusTooManyRequests || status.status == http.StatusRequestTimeout
		if status.status == http.StatusUnauthorized {
			code = orierrors.CodeProviderAuthenticationFailed
			if !credentials {
				code = orierrors.CodeProviderAPIKeyMissing
			}
		}
		var payload struct{ Error *apiError }
		if json.Unmarshal([]byte(status.detail), &payload) == nil {
			remote = payload.Error
		}
	} else {
		errors.As(err, &remote)
	}
	if remote != nil {
		switch {
		case remote.Code == "invalid_api_key":
			code = orierrors.CodeProviderAuthenticationFailed
		case remote.Code == "missing_api_key" || (remote.Type == "authentication_error" && !credentials):
			code = orierrors.CodeProviderAPIKeyMissing
		case remote.Type == "authentication_error":
			code = orierrors.CodeProviderAuthenticationFailed
		}
	}
	switch code {
	case orierrors.CodeProviderAuthenticationFailed:
		message = "The provider rejected the request credentials."
		recoverable = false
	case orierrors.CodeProviderAPIKeyMissing:
		message = "The provider requires an API key."
		recoverable = false
	}
	if status != nil && code != orierrors.CodeProviderRequestFailed {
		message = fmt.Sprintf("%s (HTTP %d)", message, status.status)
	}
	return orierrors.Wrap(err, orierrors.CategoryProvider, orierrors.SeverityError, code, message, metadata, recoverable)
}
