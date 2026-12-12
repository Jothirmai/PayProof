package stripe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"intentguard.ai/internal/provider"
)

func captureAuthorizationResponse(capturable int64, before int64, paymentID string) *http.Response {
	body := fmt.Sprintf(`{"id":"pi_fixture","livemode":false,"status":"requires_capture","amount":1500,"amount_capturable":%d,
		"currency":"usd","created":1700000000,"capture_method":"manual","amount_received":0,
		"latest_charge":{"id":"ch_fixture","livemode":false,"payment_intent":%q,"currency":"usd","captured":false,
		"payment_method_details":{"type":"card","card":{"capture_before":%d}}}}`, capturable, paymentID, before)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
}

func TestExpiryGateBlocksConfirmAndCaptureBeforeRoundTrip(t *testing.T) {
	for _, operation := range []string{"confirm", "capture"} {
		t.Run(operation, func(t *testing.T) {
			sandbox, err := NewSandboxProvider("sk_test_fixture", "whsec_fixture")
			if err != nil {
				t.Fatal(err)
			}
			posts := 0
			sandbox.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if operation == "capture" && r.Method == http.MethodGet {
					return captureAuthorizationResponse(1500, time.Now().Add(time.Hour).Unix(), "pi_fixture"), nil
				}
				posts++
				return nil, errors.New("unexpected outbound mutation")
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx = provider.WithMutationGate(ctx, func() error { cancel(); return nil })
			if operation == "confirm" {
				_, err = sandbox.ConfirmTestVisa(ctx, "pi_fixture", "stable")
			} else {
				_, err = (SandboxCheckout{SandboxProvider: sandbox}).CaptureTestPayment(ctx, "pi_fixture", "stable", 800)
			}
			if !errors.Is(err, context.Canceled) || posts != 0 {
				t.Fatalf("posts=%d error=%v", posts, err)
			}
		})
	}
}

func TestCaptureUsesAuthenticatedAmountAndDeadline(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name       string
		capturable int64
		deadline   time.Time
		paymentID  string
		allowed    bool
	}{
		{"exact capturable amount", 800, now.Add(time.Hour), "pi_fixture", true},
		{"one unit over capturable", 799, now.Add(time.Hour), "pi_fixture", false},
		{"expired authorization", 800, now, "pi_fixture", false},
		{"charge for another payment", 800, now.Add(time.Hour), "pi_other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sandbox, err := NewSandboxProvider("sk_test_fixture", "whsec_fixture")
			if err != nil {
				t.Fatal(err)
			}
			gets, posts := 0, 0
			sandbox.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents/pi_fixture" && r.URL.Query().Get("expand[]") == "latest_charge" {
					gets++
					return captureAuthorizationResponse(tc.capturable, tc.deadline.Unix(), tc.paymentID), nil
				}
				posts++
				deadline, bounded := r.Context().Deadline()
				if !tc.allowed || gets != 1 || r.Method != http.MethodPost || r.URL.Path != "/v1/payment_intents/pi_fixture/capture" ||
					r.Header.Get("Idempotency-Key") != "stable" || r.ParseForm() != nil || r.PostForm.Get("amount_to_capture") != "800" ||
					!bounded || deadline.After(tc.deadline) {
					t.Errorf("unexpected or unbounded capture request: %s %s", r.Method, r.URL.Path)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
					`{"id":"pi_fixture","livemode":false,"status":"succeeded","amount":1500,"amount_received":800,"currency":"usd","created":1700000000}`))}, nil
			})
			result, err := (SandboxCheckout{SandboxProvider: sandbox}).CaptureTestPayment(context.Background(), "pi_fixture", "stable", 800)
			if gets != 1 || (tc.allowed && (err != nil || posts != 1 || result.CapturedMinor != 800)) ||
				(!tc.allowed && (err == nil || posts != 0)) {
				t.Fatalf("gets=%d posts=%d captured=%d err=%v", gets, posts, result.CapturedMinor, err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestSettlementRejectsChargeChangedDuringReadback(t *testing.T) {
	for _, refunded := range []int64{0, 500} {
		t.Run(fmt.Sprint(refunded), func(t *testing.T) {
			sandbox, err := NewSandboxProvider("sk_test_fixture", "whsec_fixture")
			if err != nil {
				t.Fatal(err)
			}
			var paths []string
			sandbox.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Fatalf("settlement attempted a write: %s", r.Method)
				}
				paths = append(paths, r.URL.Path)
				var body string
				switch r.URL.Path {
				case "/v1/balance_transactions/txn_capture":
					body = `{"id":"txn_capture","object":"balance_transaction","source":"ch_fixture","currency":"usd","status":"pending","reporting_category":"charge","amount":1500,"fee":74,"net":1426,"available_on":1}`
				case "/v1/refunds":
					if r.URL.Query().Get("charge") != "ch_fixture" {
						t.Fatal("refund list lost charge binding")
					}
					body = `{"object":"list","data":[],"has_more":false}`
				case "/v1/payment_intents/pi_fixture":
					body = `{"id":"pi_fixture","livemode":false,"status":"succeeded","amount":1500,"amount_received":1500,"latest_charge":"ch_fixture","currency":"usd","created":1700000000}`
				case "/v1/charges/ch_fixture":
					body = fmt.Sprintf(`{"id":"ch_fixture","livemode":false,"payment_intent":"pi_fixture","status":"succeeded","captured":true,"amount_captured":1500,"amount_refunded":%d,"currency":"usd","balance_transaction":"txn_capture"}`, refunded)
				default:
					t.Fatalf("unexpected request %s", r.URL.Path)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			before := provider.CapturedCharge{ID: "ch_fixture", PaymentStatus: "succeeded", Currency: "usd", BalanceID: "txn_capture", CapturedMinor: 1500}
			got, err := sandbox.RetrieveChargeSettlement(context.Background(), "pi_fixture", before)
			switch {
			case refunded == 0 && (err != nil || got.Capture.Status != "pending"):
				t.Fatalf("stable read lost pending evidence: %+v %v", got, err)
			case refunded == 0 && (got.Capture.Fee == nil || *got.Capture.Fee != 74 || got.Capture.Net == nil || *got.Capture.Net != 1426):
				t.Fatalf("stable read lost Stripe fee and net: %+v", got.Capture)
			case refunded != 0 && (err == nil || got.Capture.ID != ""):
				t.Fatalf("stale settlement remained usable: %+v %v", got, err)
			}
			if len(paths) != 4 || paths[3] != "/v1/charges/ch_fixture" {
				t.Fatalf("missing closing charge read: %v", paths)
			}
		})
	}
}

func TestSettlementRejectsInconsistentFeeAndNet(t *testing.T) {
	sandbox, err := NewSandboxProvider("sk_test_fixture", "whsec_fixture")
	if err != nil {
		t.Fatal(err)
	}
	sandbox.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/balance_transactions/txn_capture" {
			t.Fatalf("unexpected settlement request: %s %s", r.Method, r.URL.Path)
		}
		body := `{"id":"txn_capture","object":"balance_transaction","source":"ch_fixture","currency":"usd","status":"available","reporting_category":"charge","amount":1500,"fee":74,"net":1500}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	if _, err := sandbox.retrieveSettlementBalance(context.Background(), "txn_capture", "ch_fixture", "usd", 1500); err == nil {
		t.Fatal("inconsistent fee and net qualified as settlement")
	}
}

func TestConfirmTestVisaRequest(t *testing.T) {
	sandbox, err := NewSandboxProvider("sk_test_fixture", "whsec_fixture")
	if err != nil {
		t.Fatal(err)
	}
	sandbox.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.Host != "api.stripe.com" ||
			r.URL.Path != "/v1/payment_intents/pi_fixture/confirm" || r.Header.Get("Idempotency-Key") != "confirmation" {
			t.Fatal("unexpected sandbox request")
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if len(r.PostForm) != 2 || r.PostForm.Get("payment_method") != "pm_card_visa" || r.PostForm.Get("return_url") == "" {
			t.Fatalf("unexpected confirmation form: %v", r.PostForm)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			`{"id":"pi_fixture","livemode":false,"status":"succeeded","amount":2500,"currency":"usd","created":1700000000}`,
		))}, nil
	})
	payment, err := sandbox.ConfirmTestVisa(context.Background(), "pi_fixture", "confirmation")
	if err != nil || payment.Status != "succeeded" {
		t.Fatalf("confirmation: %+v, %v", payment, err)
	}
}

func TestRetryAfterAmbiguousProviderOutcome(t *testing.T) {
	fake := NewFakeProvider("whsec_fixture")
	request := provider.CreatePaymentRequest{AmountMinor: 2500, Currency: "usd", IdempotencyKey: "stable"}
	result, err := fake.CreatePayment(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	// The provider committed, but the simulated client lost the response.
	retry, err := fake.CreatePayment(context.Background(), request)
	if err != nil || retry.ProviderID != result.ProviderID || !retry.CreatedAt.Equal(result.CreatedAt) {
		t.Fatalf("retry did not recover the original payment: %v", err)
	}
	request.AmountMinor++
	if _, err := fake.CreatePayment(context.Background(), request); err == nil {
		t.Fatal("conflicting request with the same key was accepted")
	}
	recovered, err := fake.RetrievePayment(context.Background(), result.ProviderID)
	if err != nil || recovered.AmountMinor != 2500 || fake.GetPaymentCount() != 1 {
		t.Fatalf("retry modified the provider record: %v", err)
	}
}

func TestSandboxCheckoutRequestLookup(t *testing.T) {
	sandbox, err := NewSandboxProvider("sk_test_fixture", "whsec_fixture")
	if err != nil {
		t.Fatal(err)
	}
	marker := requestMarker("fixed")
	searchMarker := marker
	createMarker, createStatus, latestCharge, received := marker, "requires_payment_method", "", int64(0)
	sandbox.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/payment_intents":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.PostForm.Get("metadata[intentguard_request]") != requestMarker("fixed") || r.Header.Get("Idempotency-Key") != "fixed" {
				t.Fatal("checkout request lacks stable provider correlation")
			}
			if r.PostForm.Has("confirm") || r.PostForm.Has("payment_method") || r.PostForm.Has("confirmation_token") {
				t.Fatal("provisioning was allowed to initiate payment")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
				`{"id":"pi_fixture","livemode":false,"status":%q,"amount":2500,"currency":"usd","created":1700000000,"latest_charge":%q,"amount_received":%d,"metadata":{"intentguard_request":%q}}`,
				createStatus, latestCharge, received, createMarker)))}, nil
		case "/v1/payment_intents/search":
			if !strings.Contains(r.URL.Query().Get("query"), requestMarker("fixed")) {
				t.Fatal("unexpected search query")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
				`{"has_more":false,"data":[{"id":"pi_fixture","livemode":false,"status":"requires_payment_method","amount":2500,"currency":"usd","created":1700000000,"metadata":{"intentguard_request":"` + searchMarker + `"}}]}`))}, nil
		default:
			t.Fatal("unexpected endpoint")
			return nil, nil
		}
	})
	checkout := SandboxCheckout{SandboxProvider: sandbox}
	request := provider.CreatePaymentRequest{IdempotencyKey: "fixed", AmountMinor: 2500, Currency: "usd"}
	created, err := checkout.CreatePayment(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	recovered, found, err := checkout.FindPaymentByRequestKey(context.Background(), "fixed")
	if err != nil || !found || recovered.ProviderID != created.ProviderID {
		t.Fatalf("failed to recover payment: %v", err)
	}
	searchMarker = requestMarker("different")
	if _, found, err := checkout.FindPaymentByRequestKey(context.Background(), "fixed"); err == nil || found {
		t.Fatalf("accepted search result with unrelated marker: found=%v err=%v", found, err)
	}
	for _, test := range []struct {
		name, marker, status, charge string
		received                     int64
	}{
		{"wrong_marker", searchMarker, createStatus, "", 0},
		{"already_processing", marker, "processing", "", 0},
		{"has_charge", marker, createStatus, "ch_fixture", 0},
		{"received_funds", marker, createStatus, "", 1500},
	} {
		t.Run(test.name, func(t *testing.T) {
			createMarker, createStatus, latestCharge, received = test.marker, test.status, test.charge, test.received
			if result, err := checkout.CreatePayment(context.Background(), request); err == nil || result.ProviderID != "" {
				t.Fatalf("unexpected provisioning response was eligible for binding: %v", err)
			}
		})
	}
}
