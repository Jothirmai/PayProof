package stripe

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestSandboxAppealSubmissionWire(t *testing.T) {
	for _, step := range []struct{ stage, field, value, status string }{
		{"initial", "evidence[uncategorized_text]", "losing_evidence_for_appeal", "under_review"},
		{"final", "evidence[appeal][card][reason_for_filing]", "winning_evidence", "appeal_under_review"},
	} {
		t.Run(step.stage, func(t *testing.T) {
			sandbox, err := NewSandboxProvider("sk_test_fixture", "whsec_fixture")
			if err != nil {
				t.Fatal(err)
			}
			var writes int
			sandbox.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				writes++
				if req.ParseForm() != nil || req.Method != http.MethodPost || req.URL.String() != "https://api.stripe.com/v1/disputes/du_appeal_fixture" ||
					req.Header.Get("Idempotency-Key") != "fixed-stage-key" || req.GetBody != nil || len(req.PostForm) != 2 ||
					req.PostForm.Get(step.field) != step.value || req.PostForm.Get("submit") != "true" {
					t.Fatalf("unapproved appeal request: %s %s %v", req.Method, req.URL, req.PostForm)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"id":"du_appeal_fixture","object":"dispute","livemode":false,"status":"` + step.status + `"}`))}, nil
			})
			adapter := SandboxCheckout{SandboxProvider: sandbox}
			if _, err := adapter.SubmitSandboxAppeal(context.Background(), "du_appeal_fixture", "fixed-stage-key", "unexpected"); err == nil || writes != 0 {
				t.Fatal("unknown stage attempted a write")
			}
			if state, err := adapter.SubmitSandboxAppeal(context.Background(), "du_appeal_fixture", "fixed-stage-key", step.stage); err != nil || state != step.status || writes != 1 {
				t.Fatalf("stage transport: %s requests=%d error=%v", state, writes, err)
			}
		})
	}
}
