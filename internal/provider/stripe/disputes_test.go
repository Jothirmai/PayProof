package stripe

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestRetrieveDisputeBalanceSource(t *testing.T) {
	for _, tc := range []struct {
		name, id, source string
		valid            bool
	}{
		{"associated Stripe dispute", "du_fixture", "du_fixture", true},
		{"associated legacy dispute", "dp_fixture", "dp_fixture", true},
		{"unrelated dispute", "du_fixture", "du_other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sandbox, err := NewSandboxProvider("sk_test_fixture", "whsec_fixture")
			if err != nil {
				t.Fatal(err)
			}
			sandbox.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if user, _, ok := r.BasicAuth(); !ok || user != "sk_test_fixture" || r.Method != http.MethodGet {
					t.Fatal("expected authenticated Stripe GET")
				}
				var body string
				switch r.URL.Path {
				case "/v1/disputes/" + tc.id:
					body = `{"id":"` + tc.id + `","object":"dispute","charge":"ch_fixture","payment_intent":"pi_fixture","status":"needs_response","currency":"usd","amount":2500,"balance_transactions":[{"id":"txn_fixture","amount":0}]}`
				case "/v1/balance_transactions/txn_fixture":
					body = `{"id":"txn_fixture","object":"balance_transaction","source":"` + tc.source + `","currency":"eur","status":"available","reporting_category":"dispute","amount":-2300,"fee":1500,"net":-3800}`
				default:
					t.Fatalf("unexpected endpoint: %s", r.URL.Path)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			result, err := (SandboxCheckout{sandbox}).RetrieveDispute(context.Background(), tc.id)
			if tc.valid {
				if err != nil || result.Currency != "usd" || len(result.Entries) != 1 || result.Entries[0].Currency != "eur" || result.Entries[0].NetMinor != -3800 {
					t.Fatalf("unexpected financial evidence: %+v, %v", result, err)
				}
			} else if err == nil {
				t.Fatal("unrelated balance movement accepted")
			}
		})
	}
}
