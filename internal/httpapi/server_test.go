package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"intentguard.ai/internal/reconcile"
)

func TestReconcileEndpoint(t *testing.T) {
	fixture, err := os.Open("../../fixtures/reconciliation_demo.json")
	if err != nil {
		t.Fatal(err)
	}
	defer fixture.Close()
	handler := Handler()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/reconcile", fixture))
	var result reconcile.Report
	if response.Code != http.StatusOK {
		t.Fatalf("status %d: %s", response.Code, response.Body)
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 10 || result.Confirmed != 2500 || result.PurchaseID != "purchase_001" {
		t.Fatalf("unexpected report: %+v", result)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/reconcile", strings.NewReader("{} {}")))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("multiple documents returned %d", response.Code)
	}
}
