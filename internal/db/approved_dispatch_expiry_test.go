package db

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
	"intentguard.ai/internal/trace"
)

type dispatchTestTransport func(*http.Request) (*http.Response, error)

func (f dispatchTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type expiryProbe struct {
	*dispatchFixture
	get func()
}

func (p *expiryProbe) RetrievePayment(ctx context.Context, id string) (provider.PaymentSnapshot, error) {
	if p.get != nil {
		p.get()
	}
	return p.dispatchFixture.RetrievePayment(ctx, id)
}

func TestDispatchEffectiveExpiryPostgres(t *testing.T) {
	d, _ := managedQuoteIntegrationDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	const merchant, account = "expiry-fixture", "acct_ExpiryFixture"
	if err := d.ProvisionMerchant(ctx, merchant, account); err != nil {
		t.Fatal(err)
	}
	if err := d.SetInitialInventory(ctx, merchant, "unit", 100); err != nil {
		t.Fatal(err)
	}
	// Only the isolated fixture may override sealed fields to make each
	// effective cutoff independently earliest, even where issuance ties it.
	for _, sql := range []string{"ALTER TABLE approved_quotes DISABLE TRIGGER approved_quotes_immutable", "ALTER TABLE approved_payment_expiry DISABLE TRIGGER approved_payment_expiry_immutable"} {
		if err := d.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	newFixture := func(t *testing.T, operation, cutoff string) (string, *expiryProbe, time.Time) {
		t.Helper()
		intent, purchase, grant := uuid.NewString(), uuid.NewString(), uuid.NewString()
		var later time.Time
		if err := d.Raw("SELECT clock_timestamp()+interval '1 hour'").Scan(&later).Error; err != nil {
			t.Fatal(err)
		}
		deadline := later.Add(-time.Minute)
		for _, st := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at) VALUES (?,'expiry',?,'usd',1500,?,'APPROVED',?)`, []any{intent, merchant, []byte("fixture"), later}},
			{`INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'expiry','pending')`, []any{purchase, intent}},
			{`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,'unit',1)`, []any{intent}},
		} {
			if err := d.Exec(st.sql, st.args...).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := d.IssueReusableGrant(ctx, ReusableGrant{ID: grant, MerchantID: merchant, Currency: "usd", CeilingMinor: 1500, ExpiresAt: later}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.ApproveQuote(ctx, QuoteApproval{PurchaseID: purchase, GrantID: grant, ItemID: "unit", Quantity: 1, UnitPriceMinor: 1500, RequestKey: strings.ReplaceAll(uuid.NewString(), "-", ""), ExpiresAt: later}); err != nil {
			t.Fatal(err)
		}
		sql, key := "", purchase
		switch cutoff {
		case "sealed":
			sql = "UPDATE approved_payment_expiry SET deadline_at=? WHERE purchase_id=?"
		case "intent":
			sql, key = "UPDATE intents SET expires_at=? WHERE id=?", intent
		case "quote":
			sql = "UPDATE approved_quotes SET expires_at=? WHERE purchase_id=?"
		case "grant":
			sql, key = "UPDATE reusable_payment_grants SET expires_at=? WHERE id=?", grant
		default:
			t.Fatal("unknown cutoff")
		}
		if err := d.Exec(sql, deadline, key).Error; err != nil {
			t.Fatal(err)
		}
		p := &expiryProbe{dispatchFixture: &dispatchFixture{accountFixture: accountFixture{FakeProvider: stripe.NewFakeProvider("whsec_fixture"), account: account}, status: "requires_payment_method"}}
		if _, err := d.RequestApprovedPayment(ctx, p, purchase); err != nil {
			t.Fatal(err)
		}
		if operation == "capture" {
			if _, err := d.DispatchApprovedPayment(ctx, p, purchase, "confirm", 0); err != nil {
				t.Fatal(err)
			}
		}
		return purchase, p, deadline
	}
	for _, at := range []string{"after_prepare", "after_transport_journal"} {
		t.Run("revocation/"+at, func(t *testing.T) {
			purchase, _, _ := newFixture(t, "confirm", "sealed")
			var payment string
			if err := d.Raw("SELECT provider_payment_id FROM payment_attempts WHERE purchase_id=?", purchase).Scan(&payment).Error; err != nil {
				t.Fatal(err)
			}
			client, err := stripe.NewSandboxProvider("sk_test_fixture", "whsec_fixture")
			if err != nil {
				t.Fatal(err)
			}
			posts := 0
			api := stripe.SandboxCheckout{SandboxProvider: client.WithTransport(func(http.RoundTripper) http.RoundTripper {
				return dispatchTestTransport(func(r *http.Request) (*http.Response, error) {
					body := fmt.Sprintf(`{"object":"account","id":%q}`, account)
					switch {
					case r.Method == "GET" && r.URL.Path == "/v1/account":
					case r.Method == "GET" && r.URL.Path == "/v1/payment_intents/"+payment,
						r.Method == "POST" && r.URL.Path == "/v1/payment_intents/"+payment+"/confirm":
						if r.Method == "POST" {
							posts++
						}
						status := "requires_payment_method"
						if posts > 0 {
							status = "requires_capture"
						}
						body = fmt.Sprintf(`{"id":%q,"status":%q,"amount":1500,"currency":"usd","capture_method":"manual","created":1700000000,"livemode":false}`, payment, status)
					default:
						return nil, fmt.Errorf("unexpected transport request %s %s", r.Method, r.URL.Path)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
			})}
			const revoke = "UPDATE intents SET status='REVOKED' WHERE id=(SELECT intent_id FROM purchases WHERE id=?)"
			attempted := false
			_, err = d.dispatchApprovedPayment(ctx, api, purchase, "confirm", 0, nil, func(phase string) {
				if phase != at {
					return
				}
				attempted = true
				if at == "after_prepare" {
					if err := d.WithContext(ctx).Exec(revoke, purchase).Error; err != nil {
						t.Fatal(err)
					}
					return
				}
				// Separate PostgreSQL session attempts to revoke while dispatch holds the intent lock.
				tx := d.WithContext(ctx).Begin()
				defer tx.Rollback()
				if err := tx.Exec("SET LOCAL lock_timeout='150ms'").Error; err != nil {
					t.Fatal(err)
				}
				err := tx.Exec(revoke, purchase).Error
				var lockError interface{ SQLState() string }
				if !errors.As(err, &lockError) || lockError.SQLState() != "55P03" || posts != 0 {
					t.Fatalf("revocation was not blocked before HTTP transport: posts=%d err=%v", posts, err)
				}
			})
			if !attempted {
				t.Fatalf("missed revocation boundary: %v", err)
			}
			if at == "after_prepare" && (!errors.Is(err, ErrApprovalRevoked) || posts != 0) {
				t.Fatalf("committed revocation: posts=%d err=%v", posts, err)
			}
			if at == "after_transport_journal" {
				if err != nil || posts != 1 {
					t.Fatalf("dispatch won the lock but did not confirm exactly once: posts=%d err=%v", posts, err)
				}
				if err := d.WithContext(ctx).Exec(revoke, purchase).Error; err != nil {
					t.Fatal(err)
				}
				if _, err := d.DispatchApprovedPayment(ctx, api, purchase, "confirm", 0); !errors.Is(err, ErrApprovalRevoked) || posts != 1 {
					t.Fatalf("post-revocation replay reached transport: posts=%d err=%v", posts, err)
				}
			}
			events, err := d.DispatchExpiryTrace(ctx, purchase)
			if err != nil {
				t.Fatal(err)
			}
			if err := trace.VerifyChain(events); err != nil {
				t.Fatal(err)
			}
			for _, monitor := range []invariants.Invariant{invariants.NewBND10(), invariants.NewBND11()} {
				if findings := monitor.Check(events, invariants.CheckContext{}); len(findings) != 0 {
					t.Fatalf("%s: %+v", monitor.ID(), findings)
				}
			}
		})
	}
	for _, operation := range []string{"confirm", "capture"} {
		amount := int64(0)
		if operation == "capture" {
			amount = 1500
		}
		posts := func(p *expiryProbe) int {
			if operation == "capture" {
				return p.captures
			}
			return p.confirms
		}
		for _, cutoff := range []string{"sealed", "intent", "quote", "grant"} {
			for _, offset := range []time.Duration{-3 * time.Second, 0, time.Microsecond} {
				t.Run(fmt.Sprintf("%s/%s/%s", operation, cutoff, offset), func(t *testing.T) {
					purchase, p, deadline := newFixture(t, operation, cutoff)
					clock := func(w dispatchExpiryWindow) time.Time {
						if !w.DeadlineAt.Equal(deadline) {
							t.Fatalf("wrong effective cutoff: %v expected %v", w.DeadlineAt, deadline)
						}
						// A virtual 1 µs remaining window verifies strict policy, but
						// a real journal/HTTP path needs a usable elapsed-time budget.
						w.DecisionAt = deadline.Add(-time.Microsecond)
						if _, ok := dispatchWindowDeadline(w, deadline, deadline); !ok {
							t.Fatal("one database tick before expiry was rejected by the policy")
						}
						return deadline.Add(offset)
					}
					_, err := d.dispatchApprovedPayment(ctx, p, purchase, operation, amount, clock, nil)
					if offset < 0 {
						if posts(p) != 1 || (err != nil && !(operation == "capture" && errors.Is(err, ErrPaymentOutcomeUnknown))) {
							t.Fatalf("active: posts=%d err=%v", posts(p), err)
						}
					} else if posts(p) != 0 || !errors.Is(err, ErrQuoteMismatch) {
						t.Fatalf("expired: posts=%d err=%v", posts(p), err)
					}
				})
			}
		}
		for _, phase := range []string{"provider_get", "after_prepare", "after_transport_journal", "lock_wait"} {
			t.Run(operation+"/"+phase, func(t *testing.T) {
				purchase, p, deadline := newFixture(t, operation, "sealed")
				var expired atomic.Bool
				clock := func(dispatchExpiryWindow) time.Time {
					if expired.Load() {
						return deadline
					}
					return deadline.Add(-10 * time.Second)
				}
				if phase == "provider_get" {
					p.get = func() { expired.Store(true) }
				}
				start := make(chan struct{})
				var once sync.Once
				barrier := func(at string) {
					if at == phase {
						expired.Store(true)
					}
					if at == "before_lock" {
						once.Do(func() { close(start) })
					}
				}
				var blocker int
				if phase == "lock_wait" {
					tx := d.WithContext(ctx).Begin()
					defer tx.Rollback()
					if err := tx.Raw("SELECT pg_backend_pid() FROM purchases WHERE id=? FOR UPDATE", purchase).Scan(&blocker).Error; err != nil {
						t.Fatal(err)
					}
					result := make(chan error, 2)
					for range 2 {
						go func() {
							_, err := d.dispatchApprovedPayment(ctx, p, purchase, operation, amount, clock, barrier)
							result <- err
						}()
					}
					<-start
					for {
						var blocked int
						if err := d.WithContext(ctx).Raw("SELECT count(*) FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))", blocker).Scan(&blocked).Error; err != nil {
							t.Fatal(err)
						}
						if blocked > 0 {
							break
						}
					}
					expired.Store(true)
					if err := tx.Commit().Error; err != nil {
						t.Fatal(err)
					}
					for range 2 {
						if err := <-result; !errors.Is(err, ErrQuoteMismatch) {
							t.Errorf("blocked caller: %v", err)
						}
					}
				} else {
					if _, err := d.dispatchApprovedPayment(ctx, p, purchase, operation, amount, clock, barrier); !errors.Is(err, ErrQuoteMismatch) {
						t.Fatalf("expiry at %s: %v", phase, err)
					}
				}
				if posts(p) != 0 {
					t.Fatalf("%s crossed expiry with %d POSTs", phase, posts(p))
				}
			})
		}
	}
}

func TestDispatchWindowStrictClockBoundary(t *testing.T) {
	issued := time.Unix(1000, 0)
	deadline := issued.Add(time.Minute)
	// The application's wall clock differs from PostgreSQL's wall clock.
	anchor := issued.Add(48 * time.Hour)
	for _, tc := range []struct {
		name    string
		dbTime  time.Time
		elapsed time.Duration
		want    bool
	}{
		{"before", deadline.Add(-time.Millisecond), 0, true},
		{"equal", deadline, 0, false},
		{"after", deadline.Add(time.Nanosecond), 0, false},
		{"scheduling delay", deadline.Add(-time.Millisecond), time.Millisecond, false},
		{"database clock went backward", issued.Add(-time.Second), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := dispatchWindowDeadline(dispatchExpiryWindow{IssuedAt: issued, DeadlineAt: deadline, DecisionAt: tc.dbTime}, anchor, anchor.Add(tc.elapsed))
			if got != tc.want {
				t.Fatalf("window accepted=%t, want %t", got, tc.want)
			}
		})
	}
	if _, ok := dispatchWindowDeadline(dispatchExpiryWindow{}, anchor, anchor); ok {
		t.Fatal("missing approval evidence accepted")
	}
}
