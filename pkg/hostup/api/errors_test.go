// SPDX-License-Identifier: Apache-2.0
package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestParseProblemDetails(t *testing.T) {
	body := []byte(`{
		"type": "https://docs.example/errors/invalid",
		"title": "Invalid request",
		"status": 400,
		"detail": "sizeGb must be between 10 and 1000",
		"code": "validation_failed",
		"requestId": "req_123",
		"errors": [{"pointer": "/sizeGb", "detail": "too small", "code": "min"}]
	}`)
	ae := newAPIError(http.StatusBadRequest, body)
	if ae.Problem == nil {
		t.Fatal("Problem not parsed")
	}
	if ae.Problem.Code != "validation_failed" {
		t.Errorf("Code = %q", ae.Problem.Code)
	}
	if ae.Problem.RequestID != "req_123" {
		t.Errorf("RequestID = %q", ae.Problem.RequestID)
	}
	if len(ae.Problem.Errors) != 1 || ae.Problem.Errors[0].Pointer != "/sizeGb" {
		t.Errorf("field errors not parsed: %+v", ae.Problem.Errors)
	}
	msg := ae.Error()
	for _, want := range []string{"400", "Invalid request", "sizeGb must be", "validation_failed", "req_123"} {
		if !strings.Contains(msg, want) {
			t.Errorf("Error() = %q, missing %q", msg, want)
		}
	}
}

func TestClassification(t *testing.T) {
	cases := []struct {
		status int
		code   string
		check  func(error) bool
		want   bool
		name   string
	}{
		{http.StatusNotFound, "", IsNotFound, true, "404 is not found"},
		{http.StatusBadRequest, "not_found", IsNotFound, true, "not_found code is not found"},
		{http.StatusConflict, "", IsConflict, true, "409 is conflict"},
		{http.StatusBadRequest, "already_attached", IsConflict, true, "already_attached code is conflict"},
		{http.StatusTooManyRequests, "", IsRateLimited, true, "429 is rate limited"},
		{http.StatusBadRequest, "volume_already_attached", IsAlreadyAttached, true, "volume_already_attached (400)"},
		{http.StatusBadRequest, "volume_not_attached", IsNotAttached, true, "volume_not_attached (400)"},
		{http.StatusBadRequest, "volume_attached", IsVolumeAttached, true, "volume_attached (400)"},
		{http.StatusConflict, "volume_operation_in_progress", IsOperationInProgress, true, "volume_operation_in_progress (409)"},
		{http.StatusBadRequest, "volume_attached", IsAlreadyAttached, false, "volume_attached is not already-attached"},
		{http.StatusBadRequest, "volume_not_attached", IsVolumeAttached, false, "volume_not_attached is not volume_attached"},
		{http.StatusConflict, "", IsAlreadyAttached, false, "bare 409 is not already-attached"},
		{http.StatusInternalServerError, "", IsNotFound, false, "500 is not not-found"},
		{http.StatusOK, "", IsNotFound, false, "200 is not not-found"},
	}
	for _, tc := range cases {
		err := newAPIError(tc.status, []byte(fmt.Sprintf(`{"code":%q,"title":"t"}`, tc.code)))
		if got := tc.check(err); got != tc.want {
			t.Errorf("%s: classification got %v, want %v (%v)", tc.name, got, tc.want, err)
		}
	}
}

func TestNonJSONErrorBody(t *testing.T) {
	ae := newAPIError(http.StatusBadGateway, []byte("<html>bad gateway</html>"))
	if ae.Problem != nil {
		t.Errorf("Problem should be nil for non-JSON body, got %+v", ae.Problem)
	}
	if ae.Code() != "" || ae.RequestID() != "" {
		t.Error("Code/RequestID should be empty")
	}
	if msg := ae.Error(); !strings.Contains(msg, "502") {
		t.Errorf("Error() = %q, want status", msg)
	}
}
