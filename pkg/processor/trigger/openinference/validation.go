package openinference

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	nuclio "github.com/nuclio/nuclio-sdk-go"
	"github.com/nuclio/nuclio/pkg/processor/worker"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// InvalidInputError lets a runtime distinguish invalid tensor requests from execution failures.
type InvalidInputError struct {
	Err error
}

func (e *InvalidInputError) Error() string { return e.Err.Error() }
func (e *InvalidInputError) Unwrap() error { return e.Err }

func inferenceHTTPError(err error) (int, string) {
	var invalid *InvalidInputError
	if errors.As(err, &invalid) {
		return http.StatusBadRequest, invalid.Error()
	}
	if errors.Is(err, worker.ErrNoAvailableWorkers) {
		return http.StatusServiceUnavailable, "No available workers"
	}
	return http.StatusInternalServerError, "Failed to process request"
}

func inferenceGRPCError(err error) error {
	var invalid *InvalidInputError
	if errors.As(err, &invalid) {
		return status.Error(codes.InvalidArgument, invalid.Error())
	}
	if errors.Is(err, worker.ErrNoAvailableWorkers) {
		return status.Error(codes.ResourceExhausted, "No available workers")
	}
	return err
}

// maxErrorMessage bounds a function error message relayed to the client.
const maxErrorMessage = 4096

// functionError reports whether the function answered with an error status and,
// if so, its message: the "error" field of a JSON body (the protocol's error
// form), otherwise the body text.
func functionError(response nuclio.Response) (int, string, bool) {
	code := response.StatusCode
	if code < http.StatusBadRequest {
		return 0, "", false
	}
	var message string
	var body struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(response.Body, &body) == nil && body.Error != nil {
		if text, ok := body.Error.(string); ok {
			message = text
		} else if encoded, err := json.Marshal(body.Error); err == nil {
			message = string(encoded)
		}
	} else {
		message = strings.TrimSpace(string(response.Body))
	}
	if message == "" {
		message = http.StatusText(code)
	}
	if len(message) > maxErrorMessage {
		message = strings.ToValidUTF8(message[:maxErrorMessage], "") + "..."
	}
	return code, message, true
}

// grpcCodeFromHTTP maps a function's HTTP error status to the closest gRPC code.
func grpcCodeFromHTTP(code int) codes.Code {
	switch code {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return codes.InvalidArgument
	case http.StatusUnauthorized:
		return codes.Unauthenticated
	case http.StatusForbidden:
		return codes.PermissionDenied
	case http.StatusNotFound:
		return codes.NotFound
	case http.StatusConflict:
		return codes.Aborted
	case http.StatusTooManyRequests:
		return codes.ResourceExhausted
	case http.StatusNotImplemented:
		return codes.Unimplemented
	case http.StatusServiceUnavailable:
		return codes.Unavailable
	case http.StatusGatewayTimeout:
		return codes.DeadlineExceeded
	}
	return codes.Internal
}
