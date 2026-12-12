package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"intentguard.ai/internal/scheduler"
)

func TestDashboardVerification(t *testing.T) {
	handler := Handler()
	page := httptest.NewRecorder()
	handler.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/dashboard/", nil))
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "PayProof Dashboard") ||
		!strings.Contains(page.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("dashboard response %d, CSP %q", page.Code, page.Header().Get("Content-Security-Policy"))
	}
	for _, mode := range []string{"control", "fault"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/dashboard/verification?mode="+mode, nil))
		var result struct {
			Schedules  int
			Failures   int
			Witness    *scheduler.Counterexample
			Regression string
		}
		if response.Code != http.StatusOK || json.NewDecoder(response.Body).Decode(&result) != nil || result.Schedules != 18 {
			t.Fatalf("mode %s returned %d and %+v", mode, response.Code, result)
		}
		if mode == "control" && (result.Failures != 0 || result.Witness != nil) {
			t.Fatalf("unexpected control failure: %+v", result)
		}
		if mode == "fault" && (result.Failures == 0 || result.Witness == nil || len(result.Witness.Steps) != 2 ||
			!strings.Contains(result.Regression, "TestFulfillmentCounterexample")) {
			t.Fatalf("invalid fault witness: %+v", result)
		}
	}
}
