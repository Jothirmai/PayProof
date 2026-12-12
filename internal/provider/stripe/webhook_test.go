package stripe

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/provider"
)

func TestWebhookVerifier(t *testing.T) {
	const secret = "whsec_local_fixture"
	v, err := NewWebhookVerifier(secret, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	body := []byte(`{"object":"event","id":"evt_test","type":"payment_intent.succeeded","livemode":false,"created":1700000000,"data":{"object":{"id":"pi_test","object":"payment_intent","status":"succeeded","amount_received":2500,"currency":"usd"}}}`)
	sign := func(raw []byte, at time.Time) string {
		mac := hmac.New(sha256.New, []byte(secret))
		fmt.Fprintf(mac, "%d.", at.Unix())
		mac.Write(raw)
		return fmt.Sprintf("t=%d,v1=%x", at.Unix(), mac.Sum(nil))
	}
	event, err := v.verifyAt(body, sign(body, now), now)
	if err != nil || event.EventID != "evt_test" || event.PaymentID != "pi_test" || !event.VerifiedSignature {
		t.Fatalf("event=%+v err=%v", event, err)
	}
	live := []byte(strings.Replace(string(body), "false", "true", 1))
	t.Run("cancellation and decline require a PaymentIntent snapshot", func(t *testing.T) {
		for _, kind := range []string{"payment_intent.canceled", "payment_intent.payment_failed"} {
			raw := []byte(fmt.Sprintf(`{"object":"event","id":"evt_valid","type":%q,"livemode":false,"created":1700000000,"data":{"object":{"id":"pi_test","object":"payment_intent","amount":2500,"currency":"usd"}}}`, kind))
			if _, err := v.verifyAt(raw, sign(raw, now), now); err != nil {
				t.Fatal(err)
			}
			foreign := []byte(strings.Replace(string(raw), `"object":"payment_intent"`, `"object":"charge","payment_intent":"pi_test"`, 1))
			if _, err := v.verifyAt(foreign, sign(foreign, now), now); err == nil {
				t.Fatalf("accepted %s for a differently typed Stripe object", kind)
			}
		}
	})
	t.Run("dedicated endpoint account isolation", func(t *testing.T) {
		bound, err := v.WithDirectAccount("acct_expected")
		if err != nil {
			t.Fatal(err)
		}
		signed := func(account string) []byte {
			return []byte(fmt.Sprintf(`{"account":%q,%s`, account, body[1:]))
		}
		for _, raw := range [][]byte{body, signed("acct_expected")} {
			if event, err := bound.verifyAt(raw, sign(raw, now), now); err != nil || event.AccountID != "acct_expected" {
				t.Fatalf("expected trusted direct binding: %q %v", event.AccountID, err)
			}
		}
		foreign := signed("acct_foreign")
		if _, err := bound.verifyAt(foreign, sign(foreign, now), now); err == nil {
			t.Fatal("dedicated endpoint accepted a conflicting signed account")
		}
		if event, err := v.verifyAt(foreign, sign(foreign, now), now); err != nil || event.AccountID != "acct_foreign" {
			t.Fatalf("unbound endpoint lost signed account evidence: %q %v", event.AccountID, err)
		}
	})
	for _, tc := range []struct {
		name   string
		raw    []byte
		header string
	}{
		{"missing signature", body, ""},
		{"changed body", append(append([]byte(nil), body...), ' '), sign(body, now)},
		{"expired signature", body, sign(body, now.Add(-6*time.Minute))},
		{"future signature", body, sign(body, now.Add(6*time.Minute))},
		{"live event", live, sign(live, now)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := v.verifyAt(tc.raw, tc.header, now); err == nil {
				t.Fatal("expected webhook rejection")
			}
		})
	}
}

func TestSandboxPaymentIntentSmoke(t *testing.T) {
	if os.Getenv("INTENTGUARD_STRIPE_SMOKE") != "1" {
		t.Skip("requires explicit sandbox smoke opt-in")
	}
	sandbox, err := NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	created, err := sandbox.CreatePayment(ctx, provider.CreatePaymentRequest{
		AmountMinor: 2500, Currency: "usd", IdempotencyKey: uuid.NewString(),
	})
	if err != nil {
		t.Fatal(err)
	}
	retrieved, err := sandbox.RetrievePayment(ctx, created.ProviderID)
	if err != nil || retrieved.ProviderID != created.ProviderID || retrieved.AmountMinor != 2500 {
		t.Fatalf("unexpected retrieved PaymentIntent: %v", err)
	}
}
