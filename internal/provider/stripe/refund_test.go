package stripe

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"intentguard.ai/internal/provider"
)

func TestRetrieveCapturedChargeDistinguishesAuthorizedCapturedAndRefundedAmounts(t *testing.T) {
	sandbox, err := NewSandboxProvider("sk_test_fixture", "whsec_fixture")
	if err != nil {
		t.Fatal(err)
	}
	sandbox.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatalf("unexpected mutation: %s", r.Method)
		}
		var body string
		switch r.URL.Path {
		case "/v1/payment_intents/pi_fixture":
			body = `{"id":"pi_fixture","livemode":false,"status":"succeeded","latest_charge":"ch_fixture","amount":1500,"amount_received":800,"currency":"usd","created":1700000000}`
		case "/v1/charges/ch_fixture":
			body = `{"id":"ch_fixture","livemode":false,"payment_intent":"pi_fixture","status":"succeeded","captured":true,"amount":1500,"amount_captured":800,"amount_refunded":700,"currency":"usd"}`
		default:
			t.Fatalf("unexpected Stripe endpoint: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	charge, err := sandbox.RetrieveCapturedCharge(context.Background(), "pi_fixture")
	if err != nil || charge.CapturedMinor != 800 || charge.RefundedMinor != 700 || charge.Currency != "usd" {
		t.Fatalf("unexpected charge evidence: %+v %v", charge, err)
	}
}

func TestRetrieveRefundBalanceUsesLinkedReportingCategory(t *testing.T) {
	for _, tc := range []struct{ category, source string }{{"partial_capture_reversal", "re_fixture"}, {"refund", "re_fixture"}, {"partial_capture_reversal", "re_foreign"}} {
		t.Run(tc.category+"/"+tc.source, func(t *testing.T) {
			sandbox, err := NewSandboxProvider("sk_test_fixture", "whsec_fixture")
			if err != nil {
				t.Fatal(err)
			}
			sandbox.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Fatalf("unexpected mutation: %s", r.Method)
				}
				var body string
				switch r.URL.Path {
				case "/v1/refunds/re_fixture":
					body = `{"id":"re_fixture","object":"refund","status":"succeeded","charge":"ch_fixture","payment_intent":"pi_fixture","amount":700,"currency":"usd","reason":null,"balance_transaction":"txn_fixture"}`
				case "/v1/balance_transactions/txn_fixture":
					body = `{"id":"txn_fixture","object":"balance_transaction","source":"` + tc.source + `","amount":-700,"currency":"usd","reporting_category":"` + tc.category + `"}`
				default:
					t.Fatalf("unexpected endpoint: %s", r.URL.Path)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			actual, err := (SandboxCheckout{SandboxProvider: sandbox}).RetrieveRefundBalance(context.Background(), "re_fixture")
			if tc.source != "re_fixture" {
				if err == nil {
					t.Fatal("accepted unrelated balance transaction")
				}
				return
			}
			if err != nil || actual.Category != tc.category || actual.AmountMinor != 700 || actual.PaymentID != "pi_fixture" {
				t.Fatalf("wrong classification: %+v %v", actual, err)
			}
		})
	}
}

func TestSandboxRefundResponse(t *testing.T) {
	const refund = `{"id":"re_fixture","object":"refund","charge":"ch_fixture","payment_intent":"pi_fixture","amount":1000,"currency":"usd","status":"succeeded","created":1700000000}`
	for _, tc := range []struct {
		name, body string
		status     int
		wantError  bool
	}{
		{"Stripe schema without livemode", refund, 200, false},
		{"wrong charge", strings.Replace(refund, "ch_fixture", "ch_other", 1), 200, true},
		{"wrong currency", strings.Replace(refund, "usd", "eur", 1), 200, true},
		{"wrong amount", strings.Replace(refund, "1000", "999", 1), 200, true},
		{"explicit live response", strings.Replace(refund, `"object":"refund"`, `"object":"refund","livemode":true`, 1), 200, true},
		{"Stripe error code", `{"error":{"code":"charge_already_refunded","message":"body should not be logged"}}`, 400, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sandbox, err := NewSandboxProvider("sk_test_fixture", "whsec_fixture")
			if err != nil {
				t.Fatal(err)
			}
			sandbox.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				status := 200
				var body string
				switch r.URL.Path {
				case "/v1/payment_intents/pi_fixture":
					body = `{"id":"pi_fixture","livemode":false,"status":"succeeded","latest_charge":"ch_fixture","amount":2500,"amount_received":2500,"currency":"usd","created":1700000000}`
				case "/v1/charges/ch_fixture":
					body = `{"id":"ch_fixture","livemode":false,"payment_intent":"pi_fixture","status":"succeeded","captured":true,"amount_captured":2500,"amount_refunded":0,"currency":"usd"}`
				case "/v1/refunds":
					if err := r.ParseForm(); err != nil {
						t.Fatal(err)
					}
					if r.Method != http.MethodPost || r.PostForm.Get("payment_intent") != "pi_fixture" ||
						r.PostForm.Get("amount") != "1000" || r.Header.Get("Idempotency-Key") != "fixed-refund" {
						t.Fatal("wrong refund request")
					}
					status, body = tc.status, tc.body
				default:
					t.Fatal("unexpected Stripe endpoint")
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			result, err := sandbox.Refund(context.Background(), provider.RefundRequest{PaymentID: "pi_fixture", AmountMinor: 1000, IdempotencyKey: "fixed-refund"})
			if (err != nil) != tc.wantError {
				t.Fatalf("unexpected result: %+v, %v", result, err)
			}
			if !tc.wantError && (result.RefundID != "re_fixture" || result.ChargeID != "ch_fixture" || result.HTTPStatus != 200) {
				t.Fatalf("missing response diagnostics: %+v", result)
			}
			if tc.status == 400 {
				var upstream *HTTPStatusError
				if !errors.As(err, &upstream) || upstream.Code != "charge_already_refunded" || strings.Contains(err.Error(), "body should not be logged") {
					t.Fatalf("unexpected Stripe error diagnostic: %v", err)
				}
			}
		})
	}
}
