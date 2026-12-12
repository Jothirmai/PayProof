package db

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"

	"intentguard.ai/internal/provider"
)

const stripePaymentIntentURL = "https://api.stripe.com/v1/payment_intents"

func checkStripeMutation(actual provider.MutationRequest, target, key string, fields url.Values) ([32]byte, error) {
	if actual.Method != http.MethodPost || actual.URL != target || actual.IdempotencyKey != key || actual.Form != fields.Encode() {
		return [32]byte{}, fmt.Errorf("%w: Stripe request fields differ from the approved operation", ErrQuoteMismatch)
	}
	return sha256.Sum256([]byte(fmt.Sprintf("%s\n%s\n%x\n%s", actual.Method, actual.URL,
		sha256.Sum256([]byte(key)), actual.Form))), nil
}
