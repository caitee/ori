package runtime

import (
	"context"
	stderrors "errors"
	"fmt"

	"ori/internal/errors"
)

// mapProviderError supplies a generic code for providers with text-only events.
func mapProviderError(err error, message string) error {
	var structured *errors.Error
	if stderrors.As(err, &structured) || stderrors.Is(err, context.Canceled) || stderrors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if err != nil && message == "" {
		message = err.Error()
	}
	return errors.Wrap(err, errors.CategoryProvider, errors.SeverityError, errors.CodeProviderRequestFailed, "Provider request failed: "+message, nil, true)
}

// mapRuntimeError maps runtime-related errors to structured errors.
func mapRuntimeError(err error, operation string) error {
	if err == nil {
		return nil
	}

	// Check if already structured
	var structuredErr *errors.Error
	if stderrors.As(err, &structuredErr) {
		return err
	}

	ctx := map[string]any{}
	if operation != "" {
		ctx["operation"] = operation
	}

	return errors.Wrap(
		err,
		errors.CategoryRuntime,
		errors.SeverityError,
		errors.CodeRuntimeInternalError,
		fmt.Sprintf("Runtime error in %s: %v", operation, err),
		ctx,
		false,
	)
}

// mapGetAPIKeyError maps getAPIKey hook errors to structured errors.
func mapGetAPIKeyError(err error, provider string) error {
	if err == nil {
		return nil
	}

	ctx := map[string]any{}
	if provider != "" {
		ctx["provider"] = provider
	}

	return errors.Wrap(
		err,
		errors.CategoryProvider,
		errors.SeverityError,
		errors.CodeProviderAPIKeyMissing,
		"Failed to retrieve API key",
		ctx,
		false,
	)
}

func toolIterationLimitError(limit int) error {
	return errors.New(errors.CategoryRuntime, errors.SeverityWarning, errors.CodeRuntimeToolIterationLimit,
		fmt.Sprintf("Stopped after reaching the limit of %d tool rounds.", limit))
}

func contextWindowError(window, outputTokens int) error {
	return errors.New(errors.CategoryRuntime, errors.SeverityWarning, errors.CodeRuntimeContextOverflow,
		fmt.Sprintf("The current request exceeds the estimated context budget (%d tokens, %d reserved for output).", window, outputTokens))
}
