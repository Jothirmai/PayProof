package stripeintegration

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/config"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider/stripe"
)

type checkoutResponseWitness struct {
	ID          string            `json:"id"`
	Live        *bool             `json:"livemode"`
	Amount      int64             `json:"amount"`
	Currency    string            `json:"currency"`
	Status      string            `json:"status"`
	Capture     string            `json:"capture_method"`
	AmountPaid  int64             `json:"amount_received"`
	Metadata    map[string]string `json:"metadata"`
	RequestID   string            `json:"request_id"`
	HTTPStatus  int               `json:"http_status"`
	AcceptedUTC time.Time         `json:"accepted_utc"`
}

func writeCheckoutEvidence(dir, name string, evidence any) error {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := json.NewEncoder(f).Encode(evidence); err != nil {
		return err
	}
	return f.Sync()
}

func TestSandboxDurableCheckoutRecovery(t *testing.T) {
	if os.Getenv("INTENTGUARD_STRIPE_CHECKOUT_SMOKE") != "1" {
		t.Skip("requires explicit Stripe sandbox opt-in")
	}
	mode := os.Getenv("INTENTGUARD_STRIPE_CHECKOUT_MODE")
	purchase := os.Getenv("INTENTGUARD_STRIPE_CHECKOUT_PURCHASE")
	dir := os.Getenv("INTENTGUARD_STRIPE_CHECKOUT_EVIDENCE_DIR")
	if _, err := uuid.Parse(purchase); err != nil || !filepath.IsAbs(dir) || (mode != "timeout" && mode != "recover") {
		t.Fatal("explicit purchase, evidence directory and checkout mode required")
	}
	cfg, err := config.FromEnv()
	if err != nil || os.Getenv("INTENTGUARD_DB_DSN") == "" {
		t.Fatal("explicit isolated database settings required")
	}
	dsn, err := url.Parse(cfg.Database.DSN)
	if err != nil || dsn.Host != "127.0.0.1:5433" || dsn.Path != "/intentguard_test" ||
		!regexp.MustCompile("^lcy08_[a-f0-9]{32}$").MatchString(dsn.Query().Get("search_path")) {
		t.Fatal("fresh localhost lcy08_ database schema required")
	}
	cfg.LogLevel = "silent"
	database, err := db.New(cfg)
	if err != nil {
		t.Fatal("could not connect to isolated checkout database")
	}
	defer database.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var fixture struct {
		Schema, Key, Account, Currency string
		Amount, Requests               int64
		Valid                          bool
	}
	query := `SELECT current_schema() AS schema,q.request_key AS key,q.stripe_account_id AS account,q.currency,q.amount_minor AS amount,
		(SELECT count(*) FROM payment_requests) AS requests,
		(approved_cart_is_valid(q.purchase_id) AND q.expires_at > clock_timestamp() + interval '3 minutes') AS valid
		FROM approved_quotes q JOIN quote_approval_claims c USING(purchase_id) WHERE q.purchase_id=?`
	if err := database.WithContext(ctx).Raw(query, purchase).Scan(&fixture).Error; err != nil ||
		fixture.Schema != dsn.Query().Get("search_path") || fixture.Account == "" || fixture.Account != os.Getenv("PAYPROOF_CHECKOUT_RECOVERY_ACCOUNT") ||
		fixture.Key == "" || fixture.Amount != 1500 || fixture.Currency != "usd" || !fixture.Valid ||
		(mode == "timeout" && fixture.Requests != 0) || (mode == "recover" && fixture.Requests != 1) {
		t.Fatal("isolated approved USD 15.00 Stripe checkout fixture does not match the authorized operation")
	}
	keyDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(fixture.Key)))
	sandbox, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
	if err != nil {
		t.Fatal(err)
	}

	var traffic []string
	var dispatched, blocked int
	var witness checkoutResponseWitness
	var deadlineObserved, simulateMiss, observedIndexMiss bool
	if mode == "recover" {
		body, err := os.ReadFile(filepath.Join(dir, "stripe-accepted.json"))
		if err != nil || json.Unmarshal(body, &witness) != nil || !witness.matches(keyDigest) {
			t.Fatal("durable Stripe acceptance witness unavailable")
		}
	}
	sandbox = sandbox.WithTransport(func(next http.RoundTripper) http.RoundTripper {
		return observationTransportFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Scheme != "https" || req.URL.Host != "api.stripe.com" {
				return nil, errors.New("unexpected checkout destination")
			}
			if req.Method == http.MethodGet {
				traffic = append(traffic, req.Method+" "+req.URL.Path)
				if simulateMiss && req.URL.Path == "/v1/payment_intents/search" {
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{\"data\":[],\"has_more\":false}"))}, nil
				}
				resp, err := next.RoundTrip(req)
				if err != nil {
					t.Logf("%s %s transport error: %v", req.Method, req.URL.Path, err)
					return nil, err
				}
				t.Logf("%s %s HTTP %d, Stripe request %s", req.Method, req.URL.Path, resp.StatusCode, resp.Header.Get("Request-Id"))
				if mode == "recover" && req.URL.Path == "/v1/payment_intents/search" && resp.StatusCode == http.StatusOK {
					body, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
					resp.Body.Close()
					if err != nil || len(body) > 1<<20 {
						return nil, errors.New("Stripe search response unreadable")
					}
					var counts struct {
						Data    []json.RawMessage `json:"data"`
						HasMore bool              `json:"has_more"`
					}
					observedIndexMiss = json.Unmarshal(body, &counts) == nil && counts.Data != nil &&
						len(counts.Data) == 0 && !counts.HasMore
					resp.Body = io.NopCloser(strings.NewReader(string(body)))
				}
				return resp, nil
			}
			if mode != "timeout" || req.Method != http.MethodPost || req.URL.Path != "/v1/payment_intents" || dispatched != 0 {
				blocked++
				return nil, errors.New("unexpected Stripe mutation blocked")
			}
			body, err := io.ReadAll(io.LimitReader(req.Body, 4096))
			req.Body.Close()
			form, parseErr := url.ParseQuery(string(body))
			if err != nil || parseErr != nil || len(form) != 4 || req.Header.Get("Idempotency-Key") != fixture.Key ||
				form.Get("amount") != "1500" || form.Get("currency") != "usd" || form.Get("capture_method") != "manual" ||
				form.Get("metadata[intentguard_request]") != keyDigest {
				return nil, errors.New("Stripe checkout request differs from authorization")
			}
			if err := writeCheckoutEvidence(dir, "stripe-create-started.json", map[string]any{
				"schema": fixture.Schema, "purchase": purchase, "account": fixture.Account, "amount_minor": 1500,
				"currency": "usd", "capture_method": "manual", "request_key_sha256": keyDigest,
			}); err != nil {
				return nil, fmt.Errorf("durable create marker: %w", err)
			}
			req.Body = io.NopCloser(strings.NewReader(string(body)))
			req.GetBody = nil
			dispatched++
			resp, err := next.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			// The fault injector witnesses Stripe's response but returns none of
			// it to the payment client. The real client deadline ends the call.
			decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&witness)
			resp.Body.Close()
			witness.RequestID, witness.HTTPStatus, witness.AcceptedUTC = resp.Header.Get("Request-Id"), resp.StatusCode, time.Now().UTC()
			if decodeErr != nil || !witness.matches(keyDigest) {
				return nil, fmt.Errorf("Stripe acceptance could not be established (HTTP %d)", resp.StatusCode)
			}
			witness.Metadata = map[string]string{"intentguard_request": keyDigest}
			if err := writeCheckoutEvidence(dir, "stripe-accepted.json", witness); err != nil {
				return nil, err
			}
			<-req.Context().Done()
			deadlineObserved = errors.Is(req.Context().Err(), context.DeadlineExceeded)
			return nil, req.Context().Err()
		})
	})
	api := stripe.SandboxCheckout{SandboxProvider: sandbox}
	readAccount, err := api.AuthenticatedAccount(ctx)
	if err != nil || readAccount != fixture.Account {
		t.Fatalf("unexpected authenticated Stripe account: %v", err)
	}

	if mode == "timeout" {
		if _, err := database.RequestApprovedPayment(ctx, api, purchase); !errors.Is(err, db.ErrPaymentOutcomeUnknown) ||
			!deadlineObserved || dispatched != 1 || blocked != 0 {
			t.Fatalf("create did not establish loss after provider acceptance: err=%v accepted=%v deadline=%v dispatched=%d blocked=%d",
				err, witness.matches(keyDigest), deadlineObserved, dispatched, blocked)
		}
		var state string
		if err := database.Raw("SELECT creation_state FROM payment_requests WHERE request_key=? AND provider_payment_id IS NULL", fixture.Key).Scan(&state).Error; err != nil ||
			state != "provider_inconclusive" {
			t.Fatal("timeout did not leave one unresolved durable checkout")
		}
		if err := writeCheckoutEvidence(dir, "client-timeout.json", map[string]any{
			"database_state": state, "client_deadline_exceeded": deadlineObserved, "response_delivered_to_payment_client": false,
			"outbound_create_posts": dispatched, "stripe_request_id": witness.RequestID, "observed_at": time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		t.Logf("Stripe accepted %s, then the payment client timed out without its response", witness.ID)
		return
	}
	if _, err := os.Stat(filepath.Join(dir, "client-timeout.json")); err != nil {
		t.Fatal("timeout stage did not complete")
	}
	simulateMiss = true
	if _, err := database.RequestApprovedPayment(ctx, api, purchase); !errors.Is(err, db.ErrPaymentOutcomeUnknown) || blocked != 0 {
		t.Fatalf("a search indexing miss did not leave recovery read-only: %v, blocked mutations=%d", err, blocked)
	}
	simulateMiss = false
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		observedIndexMiss = false
		result, err := database.RequestApprovedPayment(ctx, api, purchase)
		if err == nil {
			if result.ProviderID != witness.ID || result.Status != "requires_payment_method" || result.AmountMinor != 1500 ||
				result.Currency != "usd" || result.CaptureMethod != "manual" || result.CapturedMinor != 0 {
				t.Fatal("initial recovery returned a different Stripe payment")
			}
			break
		}
		if !errors.Is(err, db.ErrPaymentOutcomeUnknown) || !observedIndexMiss || blocked != 0 {
			t.Fatalf("checkout recovery is inconclusive beyond an observed search indexing miss: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("original Stripe checkout did not become visible before the recovery deadline")
		case <-ticker.C:
		}
	}
	result, err := database.RequestApprovedPayment(ctx, api, purchase)
	if err != nil || result.ProviderID != witness.ID || result.Status != "requires_payment_method" ||
		result.AmountMinor != 1500 || result.Currency != "usd" || result.CaptureMethod != "manual" || result.CapturedMinor != 0 {
		t.Fatalf("replay did not return the same unconfirmed Stripe payment: %v", err)
	}
	var dbEvidence struct {
		Phases, PaymentID  string
		Requests, Attempts int64
	}
	query = `SELECT string_agg(e.phase, ',' ORDER BY e.sequence) AS phases, r.provider_payment_id AS payment_id,
		(SELECT count(*) FROM payment_requests) AS requests,
		(SELECT count(*) FROM payment_attempts WHERE purchase_id=? AND provider_payment_id=r.provider_payment_id AND idempotency_key=r.request_key) AS attempts
		FROM payment_requests r JOIN checkout_creation_evidence e USING(request_key)
		WHERE r.request_key=? GROUP BY r.provider_payment_id,r.request_key`
	if err := database.Raw(query, purchase, fixture.Key).Scan(&dbEvidence).Error; err != nil ||
		dbEvidence.Phases != "prepared,possibly_sent,provider_inconclusive,reconciled,provider_confirmed" ||
		dbEvidence.PaymentID != witness.ID || dbEvidence.Attempts != 1 || dbEvidence.Requests != 1 || blocked != 0 || dispatched != 0 {
		t.Fatalf("recovery evidence mismatch: %+v, blocked mutations=%d, err=%v", dbEvidence, blocked, err)
	}
	if err := writeCheckoutEvidence(dir, "recovery.json", map[string]any{
		"schema": fixture.Schema, "purchase": purchase, "payment_intent": witness.ID, "request_key_sha256": keyDigest,
		"journal": dbEvidence, "request_methods_and_paths": traffic, "recovery_posts": dispatched,
		"blocked_mutation_attempts": blocked, "simulated_miss_blocked_recreation": true,
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("recovered %s by search and retrieval; subsequent retry reused it", witness.ID)
}

func (w checkoutResponseWitness) matches(keyDigest string) bool {
	return w.HTTPStatus == http.StatusOK && w.RequestID != "" && w.Live != nil && !*w.Live &&
		strings.HasPrefix(w.ID, "pi_") && w.Amount == 1500 && w.Currency == "usd" &&
		w.Status == "requires_payment_method" && w.Capture == "manual" && w.AmountPaid == 0 &&
		w.Metadata["intentguard_request"] == keyDigest
}
