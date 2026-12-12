package db

import (
	"errors"
	"net/http"
	"net/url"
	"testing"

	"intentguard.ai/internal/provider"
)

func TestStripeWireProvenanceRejectsSubstitutions(t *testing.T) {
	const key = "approved-operation-key"
	const target = stripePaymentIntentURL + "/pi_bound/capture"
	fields := url.Values{"amount_to_capture": {"1500"}}
	approved := provider.MutationRequest{Method: http.MethodPost, URL: target, IdempotencyKey: key, Form: fields.Encode()}
	if digest, err := checkStripeMutation(approved, target, key, fields); err != nil || digest == [32]byte{} {
		t.Fatalf("approved request rejected: %x %v", digest, err)
	}
	for name, change := range map[string]func(*provider.MutationRequest){
		"different method": func(r *provider.MutationRequest) { r.Method = http.MethodGet },
		"foreign target": func(r *provider.MutationRequest) {
			r.URL = "https://foreign.invalid/v1/payment_intents/pi_bound/capture"
		},
		"changed payment":  func(r *provider.MutationRequest) { r.URL = stripePaymentIntentURL + "/pi_other/capture" },
		"query override":   func(r *provider.MutationRequest) { r.URL += "?amount_to_capture=1" },
		"changed key":      func(r *provider.MutationRequest) { r.IdempotencyKey = "tool-supplied-key" },
		"changed amount":   func(r *provider.MutationRequest) { r.Form = "amount_to_capture=1" },
		"duplicate amount": func(r *provider.MutationRequest) { r.Form += "&amount_to_capture=1" },
		"unexpected field": func(r *provider.MutationRequest) { r.Form += "&final_capture=false" },
	} {
		t.Run(name, func(t *testing.T) {
			actual := approved
			change(&actual)
			if digest, err := checkStripeMutation(actual, target, key, fields); !errors.Is(err, ErrQuoteMismatch) || digest != [32]byte{} {
				t.Fatalf("substituted request accepted: %x %v", digest, err)
			}
		})
	}
}
