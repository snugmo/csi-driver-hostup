// SPDX-License-Identifier: Apache-2.0
//
// Error types for the HostUp API. The Problem Details shape is adapted from
// libdns-hostup (github.com/libdns/hostup, MIT, copyright Joakim Nohlgård).
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ProblemDetails is an RFC 7807 Problem Details document as returned by the
// HostUp API.
type ProblemDetails struct {
	Type      string          `json:"type"`
	Title     string          `json:"title"`
	Status    int             `json:"status"`
	Detail    string          `json:"detail"`
	Code      string          `json:"code"`
	Instance  string          `json:"instance"`
	RequestID string          `json:"requestId"`
	Timestamp string          `json:"timestamp"`
	Errors    []ProblemDetail `json:"errors,omitempty"`
}

// ProblemDetail is a field-level error within ProblemDetails.
type ProblemDetail struct {
	Pointer string `json:"pointer"`
	Detail  string `json:"detail"`
	Code    string `json:"code"`
}

// APIError is a failed API response.
type APIError struct {
	StatusCode int
	Problem    *ProblemDetails // non-nil when the body parsed as Problem Details
}

// newAPIError builds an APIError from a status code and raw body.
func newAPIError(status int, body []byte) *APIError {
	ae := &APIError{StatusCode: status}
	var pd ProblemDetails
	if err := json.Unmarshal(body, &pd); err == nil && (pd.Code != "" || pd.Title != "") {
		ae.Problem = &pd
	}
	return ae
}

func (e *APIError) Error() string {
	if e.Problem == nil {
		return fmt.Sprintf("hostup api: HTTP %d", e.StatusCode)
	}
	msg := fmt.Sprintf("hostup api: HTTP %d", e.StatusCode)
	if e.Problem.Title != "" {
		msg += " " + e.Problem.Title
	}
	if e.Problem.Detail != "" {
		msg += ": " + e.Problem.Detail
	}
	if e.Problem.Code != "" {
		msg += " (code=" + e.Problem.Code + ")"
	}
	if e.Problem.RequestID != "" {
		msg += " (requestId=" + e.Problem.RequestID + ")"
	}
	return msg
}

// Code returns the stable RFC 7807 code, or "".
func (e *APIError) Code() string {
	if e.Problem == nil {
		return ""
	}
	return e.Problem.Code
}

// RequestID returns the requestId for support escalation, or "".
func (e *APIError) RequestID() string {
	if e.Problem == nil {
		return ""
	}
	return e.Problem.RequestID
}

// The error-code vocabulary is documented per endpoint in the OpenAPI spec
// (docs/openapi.json). Classification relies primarily on HTTP status codes,
// extended with the stable codes relevant to volume management.
func isAPIError(err error, pred func(*APIError) bool) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return pred(ae)
	}
	return false
}

// IsNotFound reports whether err indicates a missing resource (HTTP 404 or
// a not-found-like stable code).
func IsNotFound(err error) bool {
	return isAPIError(err, func(ae *APIError) bool {
		return ae.StatusCode == http.StatusNotFound ||
			codeHas(ae.Code(), "not_found", "notfound", "not-found")
	})
}

// IsConflict reports whether err indicates a state conflict (HTTP 409 or a
// conflict/already-exists-like stable code), e.g. attaching a volume that is
// already attached elsewhere.
func IsConflict(err error) bool {
	return isAPIError(err, func(ae *APIError) bool {
		return ae.StatusCode == http.StatusConflict ||
			codeHas(ae.Code(), "conflict", "already_attached", "already-exists")
	})
}

// IsRateLimited reports whether err indicates the rate limit was exceeded
// (HTTP 429).
func IsRateLimited(err error) bool {
	return isAPIError(err, func(ae *APIError) bool {
		return ae.StatusCode == http.StatusTooManyRequests
	})
}

// IsAlreadyAttached reports whether err indicates the volume is already
// attached to the target VPS (400 volume_already_attached).
func IsAlreadyAttached(err error) bool {
	return isAPIError(err, func(ae *APIError) bool {
		return codeHas(ae.Code(), "volume_already_attached", "already_attached")
	})
}

// IsNotAttached reports whether err indicates the volume is not attached to
// any VPS (400 volume_not_attached), e.g. detaching an available volume.
func IsNotAttached(err error) bool {
	return isAPIError(err, func(ae *APIError) bool {
		return codeHas(ae.Code(), "volume_not_attached", "not_attached")
	})
}

// IsVolumeAttached reports whether err indicates a delete was refused
// because the volume is still attached (400 volume_attached).
func IsVolumeAttached(err error) bool {
	return isAPIError(err, func(ae *APIError) bool {
		return codeHas(ae.Code(), "volume_attached") && !codeHas(ae.Code(), "volume_not_attached")
	})
}

// IsOperationInProgress reports whether err indicates another operation on
// the same volume is still running (409 volume_operation_in_progress).
// Retrying after the running job finishes should succeed.
func IsOperationInProgress(err error) bool {
	return isAPIError(err, func(ae *APIError) bool {
		return codeHas(ae.Code(), "volume_operation_in_progress", "operation_in_progress")
	})
}

func codeHas(code string, subs ...string) bool {
	lc := strings.ToLower(code)
	for _, s := range subs {
		if strings.Contains(lc, s) {
			return true
		}
	}
	return false
}
