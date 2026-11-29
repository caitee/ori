package errors

import stderrors "errors"

// Code identifies a structured error condition.
type Code string

const (
	CodeProviderAPIKeyMissing        Code = "provider.api_key_missing"
	CodeProviderAuthenticationFailed Code = "provider.authentication_failed"
	CodeProviderRequestFailed        Code = "provider.request_failed"

	CodeToolExecutionTimeout Code = "tool.execution_timeout"
	CodeToolNotFound         Code = "tool.not_found"
	CodeToolNotAllowed       Code = "tool.not_allowed"
	CodeToolApprovalDenied   Code = "tool.approval_denied"

	CodeRuntimeContextOverflow    Code = "runtime.context_overflow"
	CodeRuntimeToolIterationLimit Code = "runtime.tool_iteration_limit"
	CodeRuntimeInternalError      Code = "runtime.internal_error"

	CodeDeliveryRejected Code = "channel.delivery_rejected"

	CodeConfigInvalid      Code = "config.invalid"
	CodeConfigMissingValue Code = "config.missing_value"
)

// IsContextOverflow reports whether err is a structured context overflow error.
func IsContextOverflow(err error) bool {
	return hasCode(err, CodeRuntimeContextOverflow)
}

// IsAPIKeyMissing reports whether err is a structured missing API key error.
func IsAPIKeyMissing(err error) bool {
	return hasCode(err, CodeProviderAPIKeyMissing)
}

// IsToolExecutionTimeout reports whether err is a structured tool timeout error.
func IsToolExecutionTimeout(err error) bool {
	return hasCode(err, CodeToolExecutionTimeout)
}

func hasCode(err error, code Code) bool {
	var structured *Error
	if !stderrors.As(err, &structured) {
		return false
	}
	return structured != nil && structured.Code == code
}

// IsDeliveryRejected reports a durable rejection by the destination channel.
func IsDeliveryRejected(err error) bool { return hasCode(err, CodeDeliveryRejected) }
