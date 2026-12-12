package processrecovery

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"net/http"
	"testing"
	"time"

	"intentguard.ai/internal/db"
)

func testMerchantAcknowledgment(t *testing.T, ctx context.Context, database *db.DB, bin, secret, payment string, env []string) {
	start := func(t *testing.T, boundary string) (*child, string) {
		t.Helper()
		p := startChild(t, ctx, bin, append(env, "INTENTGUARD_TEST_EPHEMERAL_PORT=1", "INTENTGUARD_TEST_MERCHANT_ACK_BARRIER="+boundary)...)
		return p, expectLine(t, ctx, p, "listening on ")
	}
	deliver := func(address, eventID string) (int, error) {
		now := time.Now().Unix()
		body := []byte(fmt.Sprintf(`{"object":"event","id":%q,"type":"payment_intent.succeeded","livemode":false,"created":1700000000,"data":{"object":{"id":%q,"object":"payment_intent","status":"succeeded","amount_received":2500,"currency":"usd"}}}`, eventID, payment))

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/v1/webhooks/stripe", bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		mac := hmac.New(sha256.New, []byte(secret))
		fmt.Fprintf(mac, "%d.", now)
		mac.Write(body)
		req.Header.Set("Stripe-Signature", fmt.Sprintf("t=%d,v1=%x", now, mac.Sum(nil)))
		res, err := (&http.Client{Timeout: 7 * time.Second}).Do(req)
		if err != nil {
			return 0, err
		}
		defer res.Body.Close()
		return res.StatusCode, nil
	}
	assertRows := func(t *testing.T, eventID string, want int64) {
		t.Helper()
		var evidence struct{ Events, Queued int64 }
		if err := database.Raw(`SELECT count(e.id) AS events,count(i.provider_event_id) FILTER (WHERE i.processing_state='queued') AS queued
			FROM provider_events e LEFT JOIN inbox i ON i.provider_event_id=e.id WHERE e.provider_event_id=?`, eventID).Scan(&evidence).Error; err != nil || evidence.Events != want || evidence.Queued != want {
			t.Fatalf("event=%s want=%d evidence=%+v err=%v", eventID, want, evidence, err)
		}
	}
	restarted, address := start(t, "")
	defer func() { restarted.cmd.Process.Kill(); <-restarted.done }()
	if err := database.Exec("ALTER TABLE inbox ADD CONSTRAINT ack_test_fail_write CHECK (false)").Error; err != nil {
		t.Fatal(err)
	}
	status, requestErr := deliver(address, "evt_ack_rollback")
	if err := database.Exec("ALTER TABLE inbox DROP CONSTRAINT ack_test_fail_write").Error; err != nil {
		t.Fatal(err)
	}
	if requestErr != nil || status != http.StatusServiceUnavailable {
		t.Fatalf("failed PostgreSQL write returned HTTP %d, %v", status, requestErr)
	}
	assertRows(t, "evt_ack_rollback", 0)
	for _, tc := range []struct {
		boundary string
		want     int64
	}{{"before_commit", 0}, {"after_commit", 1}} {
		t.Run(tc.boundary, func(t *testing.T) {
			p, interruptedAddress := start(t, tc.boundary)
			eventID := "evt_ack_" + tc.boundary
			result := make(chan error, 1)
			go func() {
				status, err := deliver(interruptedAddress, eventID)
				if err == nil {
					result <- fmt.Errorf("request unexpectedly received HTTP %d", status)
					return
				}
				result <- nil
			}()
			expectLine(t, ctx, p, "merchant_ack_barrier:"+tc.boundary)
			assertRows(t, eventID, tc.want)
			killAtBarrier(t, p, "merchant_ack:"+tc.boundary)
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			assertRows(t, eventID, tc.want)
			fresh, freshAddress := start(t, "")
			defer func() { fresh.cmd.Process.Kill(); <-fresh.done }()
			for range 2 {
				if status, err := deliver(freshAddress, eventID); err != nil || status != http.StatusNoContent {
					t.Fatalf("restart/replay returned HTTP %d, %v", status, err)
				}
				assertRows(t, eventID, 1)
			}
			if err := database.Exec(`DELETE FROM inbox USING provider_events e WHERE inbox.provider_event_id=e.id AND e.provider_event_id=?`, eventID).Error; err != nil {
				t.Fatal(err)
			}
			if status, err := deliver(freshAddress, eventID); err != nil || status != http.StatusServiceUnavailable {
				t.Fatalf("replay with missing inbox entry returned HTTP %d, %v", status, err)
			}
			if err := database.Exec(`DELETE FROM provider_events WHERE provider_event_id=?`, eventID).Error; err != nil {
				t.Fatal(err)
			}
		})
	}
}
