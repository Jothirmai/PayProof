package processrecovery

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/config"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/effecthttp"
	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/migrations"
	"intentguard.ai/internal/trace"
)

type child struct {
	cmd   *exec.Cmd
	lines chan string
	done  chan error
	input io.WriteCloser
}

func startChild(t *testing.T, ctx context.Context, binary string, env ...string) *child {
	return startChildWithArgs(t, ctx, binary, nil, env...)
}

func startChildWithArgs(t *testing.T, ctx context.Context, binary string, args []string, env ...string) *child {
	t.Helper()
	p := &child{cmd: exec.CommandContext(ctx, binary, args...), lines: make(chan string, 64), done: make(chan error, 1)}
	p.cmd.Env = append(os.Environ(), env...)
	in, err := p.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	p.input = in
	reader, writer := io.Pipe()
	p.cmd.Stdout, p.cmd.Stderr = writer, writer
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(p.lines)
		scan := bufio.NewScanner(reader)
		for scan.Scan() {
			select {
			case p.lines <- scan.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { p.done <- p.cmd.Wait(); writer.Close(); close(p.done) }()
	t.Cleanup(func() { p.cmd.Process.Kill(); <-p.done; reader.Close() })
	return p
}

func expectLine(t *testing.T, ctx context.Context, p *child, marker string) string {
	t.Helper()
	var output []string
	for {
		select {
		case line, ok := <-p.lines:
			if !ok {
				t.Fatalf("child exited before %q: %s", marker, strings.Join(output, "\n"))
			}
			if strings.Contains(line, marker) {
				return line[strings.Index(line, marker)+len(marker):]
			}
			output = append(output, line)
		case <-ctx.Done():
			t.Fatalf("waiting for child marker %q: %v\n%s", marker, ctx.Err(), strings.Join(output, "\n"))
		}
	}
}

func killAtBarrier(t *testing.T, p *child, boundary string) {
	t.Helper()
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	err := <-p.done
	if err == nil || p.cmd.ProcessState.Success() {
		t.Fatalf("process did not report termination at %s", boundary)
	}
	t.Logf("boundary=%s child_exit=%d (%s)", boundary, p.cmd.ProcessState.ExitCode(), p.cmd.ProcessState)
}

func TestMerchantWorkerProcessRecoveryPostgres(t *testing.T) {
	if os.Getenv("INTENTGUARD_PROCESS_RECOVERY") != "1" {
		t.Skip("requires local PostgreSQL and child executables")
	}
	cfg, err := config.FromEnv()
	if err != nil || os.Getenv("INTENTGUARD_DB_DSN") == "" {
		t.Fatal("explicit test database configuration required")
	}
	cfg.LogLevel = "silent"
	admin, err := db.New(cfg)
	if err != nil {
		t.Fatal("could not connect to test database")
	}
	defer admin.Close()
	schema := "ig_recovery_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal("could not create isolated test schema")
	}
	// Child cleanup must precede schema removal.
	t.Cleanup(func() {
		cleanup, err := db.New(cfg)
		if err != nil {
			t.Error("could not connect for isolated schema cleanup")
			return
		}
		defer cleanup.Close()
		if err := cleanup.Exec("DROP SCHEMA " + schema + " CASCADE").Error; err != nil {
			t.Error("could not drop isolated test schema")
		}
	})
	dsn := cfg.Database.DSN
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		parsed, err := url.Parse(dsn)
		if err != nil {
			t.Fatal("invalid test database URL")
		}
		q := parsed.Query()
		q.Set("search_path", schema)
		parsed.RawQuery = q.Encode()
		dsn = parsed.String()
	} else {
		dsn += " search_path=" + schema
	}
	childConfig := *cfg
	childConfig.Database.DSN = dsn
	database, err := db.New(&childConfig)
	if err != nil {
		t.Fatal("could not open isolated schema")
	}
	defer database.Close()

	setupCtx, cancelSetup := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancelSetup()
	pool, err := database.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrations.Apply(setupCtx, pool); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	build := func(name, path string) string {
		t.Helper()
		bin := filepath.Join(tmp, name+".exe")
		cmd := exec.CommandContext(setupCtx, "go", "build", "-tags", "intentguard_process_test", "-o", bin, path)
		cmd.Dir = "../.."
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", name, err, output)
		}
		return bin
	}
	merchantBin := build("merchant", "./refapps/merchant-safe")
	workerBin := build("worker", "./cmd/worker")
	compensationBin := build("compensation", "./refapps/compensation")
	operatorBin := build("operator", "./cmd/intentguard")
	fulfillmentBin := build("fulfillment", "./refapps/fulfillment")
	cancelSetup()
	// Leave the recovery budget for running the scenarios after setup and builds.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	id, purchase, attempt := uuid.NewString(), uuid.NewString(), uuid.NewString()
	const payment = "pi_process_fixture"
	for _, item := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO intents (id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
            VALUES (?,'fixture','fixture','usd',2500,?,'APPROVED',now()+interval '1 hour')`, []any{id, []byte("fixture")}},
		{"INSERT INTO purchases (id,intent_id,merchant_order_ref,state) VALUES (?,?,'test','pending')", []any{purchase, id}},
		{`INSERT INTO payment_attempts (id,purchase_id,provider,provider_payment_id,idempotency_key,amount_minor,currency,state)
          VALUES (?,?,'stripe',?, ?,2500,'usd','pending')`, []any{attempt, purchase, payment, attempt}},
	} {
		if err := database.Exec(item.sql, item.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	const secret = "whsec_process_fixture"
	childEnv := []string{"INTENTGUARD_DB_DSN=" + dsn, "INTENTGUARD_STRIPE_WEBHOOK_SECRET=" + secret, "INTENTGUARD_TEST_LEGACY_FIXTURES=1"}
	t.Run("acknowledgment_discipline", func(t *testing.T) {
		testMerchantAcknowledgment(t, ctx, database, merchantBin, secret, payment, childEnv)
	})
	merchant := startChild(t, ctx, merchantBin, append(childEnv, "INTENTGUARD_TEST_EPHEMERAL_PORT=1")...)
	address := expectLine(t, ctx, merchant, "listening on ")
	// A deterministic signed fixture is replayed byte-for-byte.
	now := time.Now().Unix()
	body := []byte(fmt.Sprintf(`{"object":"event","id":"evt_process_fixture","type":"payment_intent.succeeded","livemode":false,"created":%d,"data":{"object":{"id":"%s","object":"payment_intent","status":"succeeded","amount_received":2500,"currency":"usd"}}}`, now, payment))
	client := &http.Client{Timeout: 5 * time.Second}
	send := func() int {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, "POST", "http://"+address+"/v1/webhooks/stripe", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		timestamp := time.Now().Unix()
		mac := hmac.New(sha256.New, []byte(secret))
		fmt.Fprintf(mac, "%d.", timestamp)
		mac.Write(body)
		request.Header.Set("Stripe-Signature", fmt.Sprintf("t=%d,v1=%x", timestamp, mac.Sum(nil)))
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	deliver := func(discard bool) {
		t.Helper()
		status := send()
		if discard {
			t.Log("client discarded acknowledgment")
			return
		}
		if status != http.StatusNoContent {
			t.Fatalf("webhook returned %d", status)
		}
	}
	check := func(inbox string, receipts int64) {
		t.Helper()
		var result struct {
			Inbox                          string
			Events, Receipts, OtherEffects int64
		}
		err := database.Raw(`
          SELECT COALESCE(min(i.processing_state),'') AS inbox, count(*) AS events,
            (SELECT count(*) FROM business_effects WHERE purchase_id = ? AND effect_type = 'sandbox_receipt') AS receipts,
            (SELECT count(*) FROM business_effects WHERE purchase_id = ? AND effect_type <> 'sandbox_receipt') AS other_effects
          FROM inbox i JOIN provider_events e ON e.id=i.provider_event_id WHERE e.verified_signature
        `, purchase, purchase).Scan(&result).Error
		t.Logf("database=%+v", result)
		if err != nil || result.Inbox != inbox || result.Events != 1 || result.Receipts != receipts || result.OtherEffects != 0 {
			t.Fatalf("expected one event, inbox=%s receipts=%d: %v", inbox, receipts, err)
		}
	}
	deliver(true)
	check("queued", 0)
	before := startChild(t, ctx, workerBin, append(childEnv, "INTENTGUARD_TEST_BARRIER=before_commit")...)
	expectLine(t, ctx, before, "barrier:before_commit")
	check("queued", 0)
	t.Run("same_event_worker_contention", func(t *testing.T) {
		// The first process still holds the inbox row lock with an uncommitted effect.
		deliver(false)
		contender := startChild(t, ctx, workerBin, append(childEnv, "INTENTGUARD_TEST_BARRIER=claim_skipped")...)
		expectLine(t, ctx, contender, "barrier:claim_skipped")
		check("queued", 0)
		killAtBarrier(t, contender, "contending_worker_skipped_locked_event")
	})
	killAtBarrier(t, before, "before_commit")
	deliver(false)
	check("queued", 0)

	after := startChild(t, ctx, workerBin, append(childEnv, "INTENTGUARD_TEST_BARRIER=after_commit")...)
	expectLine(t, ctx, after, "barrier:after_commit")
	check("processed", 1)
	var committedAttempts int
	if err := database.Raw("SELECT attempt_count FROM inbox").Scan(&committedAttempts).Error; err != nil || committedAttempts != 1 {
		t.Fatalf("same event committed %d applications: %v", committedAttempts, err)
	}
	killAtBarrier(t, after, "after_commit")
	deliver(false)
	// A second signed event ID for the same payment is processed while two
	// restarted workers compete. Only one worker can claim its inbox row.
	body = bytes.Replace(body, []byte("evt_process_fixture"), []byte("evt_process_second"), 1)
	deliver(false)
	workers := []*child{
		startChild(t, ctx, workerBin, append(childEnv, "INTENTGUARD_TEST_BARRIER=after_commit", "INTENTGUARD_TEST_START_GATE=1")...),
		startChild(t, ctx, workerBin, append(childEnv, "INTENTGUARD_TEST_BARRIER=after_commit", "INTENTGUARD_TEST_START_GATE=1")...),
	}
	for _, worker := range workers {
		expectLine(t, ctx, worker, "barrier:worker_ready")
	}
	for _, worker := range workers {
		if _, err := worker.input.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	reached := make(chan bool, 2)
	for _, worker := range workers {
		go func(p *child) {
			for line := range p.lines {
				if strings.Contains(line, "barrier:after_commit") {
					reached <- true
					return
				}
			}
		}(worker)
	}
	select {
	case <-reached:
	case <-ctx.Done():
		t.Fatal("neither worker committed the second event")
	}
	var processed, receipts int64
	if err := database.Raw("SELECT count(*) FROM inbox WHERE processing_state='processed'").Scan(&processed).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Raw("SELECT count(*) FROM business_effects WHERE purchase_id = ?", purchase).Scan(&receipts).Error; err != nil {
		t.Fatal(err)
	}
	t.Logf("competing_workers=2 processed=%d local_effects=%d", processed, receipts)
	if processed != 2 || receipts != 1 {
		t.Fatal("inbox recovery did not converge")
	}
	for _, worker := range workers {
		killAtBarrier(t, worker, "competing_worker_shutdown")
	}

	// Exercise a separately running service and a separately committed outbox.
	token := uuid.NewString() + uuid.NewString()
	serviceEnv := append(childEnv, "INTENTGUARD_REFERENCE_EFFECT_TOKEN="+token, "INTENTGUARD_REFERENCE_EFFECT_PORT=0")
	destination := startChild(t, ctx, compensationBin, serviceEnv...)
	effectAddress := "http://" + expectLine(t, ctx, destination, "reference compensation listening on ")
	adapter, err := effecthttp.NewClient(effectAddress, token)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Exec("INSERT INTO reference_external_entitlements(purchase_id) VALUES (?)", purchase).Error; err != nil {
		t.Fatal(err)
	}
	key := "reverse-entitlement:" + purchase
	if err := database.Exec("INSERT INTO compensation_jobs(effect_key,purchase_id) VALUES (?,?)", key, purchase).Error; err != nil {
		t.Fatal(err)
	}
	workerEffectEnv := append(childEnv, "INTENTGUARD_REFERENCE_EFFECT_URL="+effectAddress, "INTENTGUARD_REFERENCE_EFFECT_TOKEN="+token)
	interrupted := startChild(t, ctx, workerBin, append(workerEffectEnv, "INTENTGUARD_TEST_COMPENSATION_BARRIER=before_compensation_commit")...)
	expectLine(t, ctx, interrupted, "barrier:before_compensation_commit")
	applied, err := adapter.Applied(ctx, key, purchase)
	if err != nil || !applied {
		t.Fatalf("independent destination evidence before worker commit: %v %v", applied, err)
	}
	killAtBarrier(t, interrupted, "before_compensation_commit")
	var state string
	if err := database.Raw("SELECT state FROM compensation_jobs WHERE effect_key=?", key).Scan(&state).Error; err != nil || state != "queued" {
		t.Fatalf("worker kill lost queued outbox: %q %v", state, err)
	}
	killAtBarrier(t, destination, "after_destination_commit")
	destination = startChild(t, ctx, compensationBin, serviceEnv...)
	effectAddress = "http://" + expectLine(t, ctx, destination, "reference compensation listening on ")
	adapter, err = effecthttp.NewClient(effectAddress, token)
	if err != nil {
		t.Fatal(err)
	}
	applied, err = adapter.Applied(ctx, key, purchase)
	if err != nil || !applied {
		t.Fatalf("destination restart lost its applied effect: %v %v", applied, err)
	}
	resumed := startChild(t, ctx, workerBin, append(childEnv, "INTENTGUARD_REFERENCE_EFFECT_URL="+effectAddress,
		"INTENTGUARD_REFERENCE_EFFECT_TOKEN="+token, "INTENTGUARD_TEST_COMPENSATION_BARRIER=after_compensation_commit")...)
	expectLine(t, ctx, resumed, "barrier:after_compensation_commit")
	killAtBarrier(t, resumed, "after_compensation_commit")
	var observed struct{ Completed, Effects, ReadbackOnly int64 }
	if err := database.Raw(`
        SELECT (SELECT count(*) FROM compensation_jobs WHERE effect_key=? AND state='completed') AS completed,
               (SELECT count(*) FROM reference_compensation_inbox WHERE effect_key=?) AS effects,
               (SELECT count(*) FROM compensation_observations WHERE effect_key=?
                 AND request_disposition='not_sent' AND destination_disposition='applied') AS readback_only
    `, key, key, key).Scan(&observed).Error; err != nil || observed.Completed != 1 || observed.Effects != 1 || observed.ReadbackOnly != 1 {
		t.Fatalf("restarted compensation did not converge: %+v %v", observed, err)
	}
	t.Logf("compensation recovery outbox=%d destination_reversals=%d", observed.Completed, observed.Effects)

	const managedAccount = "acct_ManagedFixture"
	const managedMerchant = "managed-fixture"
	const managedPayment = "pi_managed_fixture"
	managedIntent, managedPurchase := uuid.NewString(), uuid.NewString()
	if err := database.ProvisionMerchant(ctx, managedMerchant, managedAccount); err != nil {
		t.Fatal(err)
	}
	if err := database.SetInitialInventory(ctx, managedMerchant, "fixture-item", 2); err != nil {
		t.Fatal(err)
	}
	if err := database.Exec(`
        INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
        VALUES (?,'fixture',?,'usd',2500,?,'APPROVED',now()+interval '1 hour')
    `, managedIntent, managedMerchant, []byte("managed")).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Exec("INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'managed-fixture','pending')", managedPurchase, managedIntent).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Exec(`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,'fixture-item',2)`, managedIntent).Error; err != nil {
		t.Fatal(err)
	}
	grantID := uuid.NewString()
	grantFile := filepath.Join(tmp, "grant.json")
	grantSpec, err := json.Marshal(db.ReusableGrant{ID: grantID, MerchantID: managedMerchant, Currency: "usd", CeilingMinor: 2500, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(grantFile, grantSpec, 0600); err != nil {
		t.Fatal(err)
	}
	issued := startChildWithArgs(t, ctx, operatorBin, []string{"operator", "issue-reusable-grant", "--input", grantFile}, childEnv...)
	if err := <-issued.done; err != nil {
		t.Fatal("operator could not issue reusable grant", err)
	}
	checkBudget := func(reserved, committed int64) {
		t.Helper()
		var seen struct{ ReservedMinor, CommittedMinor int64 }
		if err := database.Raw("SELECT reserved_minor,committed_minor FROM reusable_payment_grants WHERE id=?", grantID).Scan(&seen).Error; err != nil || seen.ReservedMinor != reserved || seen.CommittedMinor != committed {
			t.Fatalf("grant budget: %+v %v", seen, err)
		}
	}
	input := db.QuoteApproval{GrantID: grantID, PurchaseID: managedPurchase, ItemID: "fixture-item", Quantity: 2, UnitPriceMinor: 1250,
		RequestKey: uuid.NewString(), ExpiresAt: time.Now().Add(15 * time.Minute)}
	quoteFile := filepath.Join(tmp, "approval.json")
	quoteJSON, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(quoteFile, quoteJSON, 0600); err != nil {
		t.Fatal(err)
	}
	operatorArgs := []string{"operator", "approve-quote", "--input", quoteFile}
	for _, boundary := range []string{"before_quote_commit", "after_quote_commit"} {
		approving := startChildWithArgs(t, ctx, operatorBin, operatorArgs, append(childEnv, "INTENTGUARD_TEST_QUOTE_BARRIER="+boundary)...)
		expectLine(t, ctx, approving, "barrier:"+boundary)
		killAtBarrier(t, approving, boundary)
		var observed struct{ Quotes, Claims, Seals int64 }
		want := int64(0)
		if boundary == "after_quote_commit" {
			want = 1
		}
		if err := database.Raw(`
            SELECT (SELECT count(*) FROM approved_quotes WHERE purchase_id=?) AS quotes,
                   (SELECT count(*) FROM quote_approval_claims WHERE intent_id=?) AS claims,
                   (SELECT count(*) FROM approved_cart_seals WHERE purchase_id=? AND approved_cart_is_valid(purchase_id)) AS seals
        `, managedPurchase, managedIntent, managedPurchase).Scan(&observed).Error; err != nil || observed.Quotes != want || observed.Claims != want || observed.Seals != want {
			t.Fatalf("quote boundary evidence: %+v %v", observed, err)
		}
		t.Logf("operator boundary=%s quotes=%d claims=%d seals=%d", boundary, observed.Quotes, observed.Claims, observed.Seals)
		checkBudget(want*2500, 0)
	}
	retry := startChildWithArgs(t, ctx, operatorBin, operatorArgs, childEnv...)
	if err := <-retry.done; err == nil {
		t.Fatal("operator replay after restart approved a second quote")
	}
	t.Run("cross_purchase_approval_replay_after_restart", func(t *testing.T) {
		other := uuid.NewString()
		if err := database.Exec("INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'replayed-cart','pending')", other, managedIntent).Error; err != nil {
			t.Fatal(err)
		}
		replayed := input
		// Omit the grant to isolate the durable single-use claim from the
		// exhausted reusable-grant budget.
		replayed.PurchaseID, replayed.GrantID, replayed.RequestKey, replayed.Quantity = other, "", uuid.NewString(), 1
		changed, err := json.Marshal(replayed)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(tmp, "replayed-approval.json")
		if err := os.WriteFile(file, changed, 0600); err != nil {
			t.Fatal(err)
		}
		process := startChildWithArgs(t, ctx, operatorBin, []string{"operator", "approve-quote", "--input", file}, childEnv...)
		if err := <-process.done; err == nil {
			t.Fatal("restarted operator reused the approval across purchases and carts")
		}
		var counts struct{ Quotes, Claims int64 }
		if err := database.Raw(`SELECT (SELECT count(*) FROM approved_quotes WHERE purchase_id=?) AS quotes,
			(SELECT count(*) FROM quote_approval_claims WHERE intent_id=? AND purchase_id=?) AS claims`, other, managedIntent, managedPurchase).Scan(&counts).Error; err != nil || counts.Quotes != 0 || counts.Claims != 1 {
			t.Fatalf("replay altered durable quote or claim state: %+v %v", counts, err)
		}
		newIntent, newPurchase := uuid.NewString(), uuid.NewString()
		if err := database.Exec(`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
			SELECT ?,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at FROM intents WHERE id=?`, newIntent, managedIntent).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.Exec(`INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'replayed-key','pending')`, newPurchase, newIntent).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.Exec(`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,'fixture-item',2)`, newIntent).Error; err != nil {
			t.Fatal(err)
		}
		replayed.PurchaseID, replayed.RequestKey = newPurchase, input.RequestKey
		changed, err = json.Marshal(replayed)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, changed, 0600); err != nil {
			t.Fatal(err)
		}
		process = startChildWithArgs(t, ctx, operatorBin, []string{"operator", "approve-quote", "--input", file}, childEnv...)
		if err := <-process.done; err == nil {
			t.Fatal("operator reused a checkout key across different intents")
		}
		var dispositions int64
		if err := database.Raw(`SELECT count(*) FROM managed_approval_replay_evidence WHERE approval_id=?
			AND winning_purchase_id=? AND rejected_purchase_id=? AND rejected_key_hash=sha256(convert_to(?,'UTF8'))`,
			managedIntent, managedPurchase, newPurchase, input.RequestKey).Scan(&dispositions).Error; err != nil || dispositions != 1 {
			t.Fatalf("cross-intent replay had no durable disposition: %d %v", dispositions, err)
		}
	})
	var providerMu sync.Mutex
	for _, scenario := range []struct {
		name                                 string
		stopBeforeReplay, loseReplayResponse bool
	}{
		{name: "checkout_crash_after_wire_gate_before_provider"},
		{name: "checkout_crash_after_replay_gate_before_provider", stopBeforeReplay: true},
		{name: "checkout_crash_after_replay_gate_and_provider_acceptance", loseReplayResponse: true},
	} {
		loseReplayResponse := scenario.loseReplayResponse
		t.Run(scenario.name, func(t *testing.T) {
			newIntent, purchase := uuid.NewString(), uuid.NewString()
			for _, entry := range []struct {
				query string
				args  []any
			}{
				{`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
				SELECT ?,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at FROM intents WHERE id=?`, []any{newIntent, managedIntent}},
				{`INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'wire-gate','pending')`, []any{purchase, newIntent}},
				{`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,'fixture-item',2)`, []any{newIntent}},
			} {
				if err := database.Exec(entry.query, entry.args...).Error; err != nil {
					t.Fatal(err)
				}
			}
			quote := input
			quote.PurchaseID, quote.GrantID, quote.RequestKey = purchase, "", uuid.NewString()
			if _, err := database.ApproveQuote(ctx, quote); err != nil {
				t.Fatal(err)
			}
			var creates, searches, listReads atomic.Int64
			var candidateUnavailable, conflictingList atomic.Bool
			providerAccepted := make(chan struct{}, 1)
			finishResponse := make(chan struct{})
			var finished sync.Once
			resumedPayment := "pi_checkout_gate_recovered"
			if loseReplayResponse {
				resumedPayment += "_after_lost_response"
			}
			paymentJSON := fmt.Sprintf(`{"id":%q,"object":"payment_intent","livemode":false,"status":"requires_payment_method","amount":2500,"amount_received":0,"currency":"usd","capture_method":"manual","created":%d,"metadata":{"intentguard_request":%q}}`, resumedPayment, time.Now().Unix(), fmt.Sprintf("%x", sha256.Sum256([]byte(quote.RequestKey))))
			wrongPayment := "pi_wrong_checkout_marker"
			wrongJSON := strings.ReplaceAll(strings.ReplaceAll(paymentJSON, resumedPayment, wrongPayment), fmt.Sprintf("%x", sha256.Sum256([]byte(quote.RequestKey))), strings.Repeat("0", 64))
			missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/account":
					_ = json.NewEncoder(w).Encode(map[string]string{"id": managedAccount, "object": "account"})
				case r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents/search":
					searches.Add(1)
					_, _ = w.Write([]byte(`{"data":[],"has_more":false}`))
				case r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents":
					listReads.Add(1)
					if creates.Load() != 1 {
						w.WriteHeader(404)
						return
					}
					if conflictingList.Load() {
						conflict := strings.ReplaceAll(paymentJSON, resumedPayment, wrongPayment)
						_, _ = w.Write([]byte(`{"object":"list","data":[` + paymentJSON + `,` + conflict + `],"has_more":false}`))
						return
					}
					if loseReplayResponse {
						_, _ = w.Write([]byte(`{"object":"list","data":[],"has_more":false}`))
						return
					}
					_, _ = w.Write([]byte(`{"object":"list","data":[` + paymentJSON + `],"has_more":false}`))
				case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
					creates.Add(1)
					if r.Header.Get("Idempotency-Key") != quote.RequestKey || r.ParseForm() != nil || r.PostForm.Get("amount") != "2500" || r.PostForm.Get("capture_method") != "manual" {
						t.Error("resumed create changed the original wire parameters")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if loseReplayResponse {
						select {
						case providerAccepted <- struct{}{}:
						default:
						}
						<-finishResponse
						return
					}
					_, _ = w.Write([]byte(paymentJSON))
				case r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents/"+resumedPayment:
					_, _ = w.Write([]byte(paymentJSON))
				case r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents/"+wrongPayment:
					if candidateUnavailable.Load() {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_, _ = w.Write([]byte(wrongJSON))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer func() { finished.Do(func() { close(finishResponse) }); missing.Close() }()
			env := append(append([]string(nil), childEnv...), "INTENTGUARD_TEST_STRIPE_FIXTURE_URL="+missing.URL, "STRIPE_TEST_SECRET_KEY=sk_test_local_fixture")
			args := []string{"sandbox-checkout", "--purchase", purchase}
			resumeArgs := append(append([]string(nil), args...), "--resume-original")
			fresh := startChildWithArgs(t, ctx, operatorBin, resumeArgs, env...)
			if err := <-fresh.done; err == nil || creates.Load() != 0 || searches.Load() != 0 {
				t.Fatal("same-key replay accepted a fresh checkout")
			}
			stopped := startChildWithArgs(t, ctx, operatorBin, args, append(env, "INTENTGUARD_TEST_STRIPE_BEFORE_POST=1")...)
			expectLine(t, ctx, stopped, "barrier:before_stripe_post")
			killAtBarrier(t, stopped, "checkout_after_wire_gate_before_provider")
			for range 2 {
				restarted := startChildWithArgs(t, ctx, operatorBin, args, env...)
				if err := <-restarted.done; err == nil {
					t.Fatal("an ambiguous checkout with no provider object was reported as recovered")
				}
			}
			var ambiguous bool
			if err := database.Raw(`SELECT r.creation_state='provider_inconclusive' AND r.provider_payment_id IS NULL
			AND EXISTS (SELECT 1 FROM managed_checkout_wire_evidence w WHERE w.purchase_id=?)
			AND NOT EXISTS (SELECT 1 FROM payment_attempts a WHERE a.purchase_id=?)
			FROM payment_requests r WHERE r.request_key=?`, purchase, purchase, quote.RequestKey).Scan(&ambiguous).Error; err != nil || !ambiguous || creates.Load() != 0 || searches.Load() != 2 {
				t.Fatalf("checkout gate recovery: unresolved=%t create=%d search=%d error=%v", ambiguous, creates.Load(), searches.Load(), err)
			}
			t.Log("post-gate crash retained one unresolved request after two read-only restarts")
			if err := database.Exec("UPDATE intents SET expires_at=clock_timestamp()-interval '1 second' WHERE id=?", newIntent).Error; err != nil {
				t.Fatal(err)
			}
			expired := startChildWithArgs(t, ctx, operatorBin, resumeArgs, env...)
			if err := <-expired.done; err == nil || creates.Load() != 0 || searches.Load() != 3 {
				t.Fatal("expired checkout replay crossed the provider write boundary")
			}
			if err := database.Exec("UPDATE intents SET expires_at=clock_timestamp()+interval '1 hour' WHERE id=?", newIntent).Error; err != nil {
				t.Fatal(err)
			}
			if scenario.stopBeforeReplay {
				replay := startChildWithArgs(t, ctx, operatorBin, resumeArgs, append(env, "INTENTGUARD_TEST_STRIPE_BEFORE_POST=1")...)
				expectLine(t, ctx, replay, "barrier:before_stripe_post")
				killAtBarrier(t, replay, "checkout_after_replay_gate_before_provider")
				for _, restartArgs := range [][]string{resumeArgs, append(append([]string(nil), args...), "--reconcile-only")} {
					restarted := startChildWithArgs(t, ctx, operatorBin, restartArgs, env...)
					if err := <-restarted.done; err == nil {
						t.Fatal("the consumed replay gate unexpectedly resolved without evidence")
					}
				}
				var unresolved bool
				if err := database.Raw(`SELECT r.creation_state='provider_inconclusive' AND r.provider_payment_id IS NULL
					AND EXISTS (SELECT 1 FROM managed_checkout_replay_gate g JOIN managed_checkout_wire_evidence w USING(purchase_id)
					WHERE g.purchase_id=? AND g.request_sha256=w.request_sha256)
					AND NOT EXISTS (SELECT 1 FROM payment_attempts a WHERE a.purchase_id=?)
					FROM payment_requests r WHERE r.request_key=?`, purchase, purchase, quote.RequestKey).Scan(&unresolved).Error; err != nil || !unresolved || creates.Load() != 0 {
					t.Fatalf("post-replay-gate crash: unresolved=%t creates=%d err=%v", unresolved, creates.Load(), err)
				}
				t.Log("consumed replay gate stayed unresolved across restart with zero provider POSTs")
				return
			}
			resume := resumeArgs
			if loseReplayResponse {
				replay := startChildWithArgs(t, ctx, operatorBin, resumeArgs, env...)
				select {
				case <-providerAccepted:
				case <-ctx.Done():
					t.Fatal("replay never reached the provider witness")
				}
				killAtBarrier(t, replay, "after_checkout_replay_gate_and_provider_acceptance")
				finished.Do(func() { close(finishResponse) })
				resume = append(append([]string(nil), args...), "--reconcile-only")
				hidden := startChildWithArgs(t, ctx, operatorBin, resume, env...)
				expectLine(t, ctx, hidden, "payment outcome unknown")
				if err := <-hidden.done; err == nil || creates.Load() != 1 || listReads.Load() != 1 {
					t.Fatal("an empty provider list resolved the checkout or triggered a write")
				}
				saved := body
				defer func() { body = saved }()
				deliverCreated := func(eventID, paymentID string) {
					body = []byte(fmt.Sprintf(`{"id":%q,"account":%q,"object":"event","type":"payment_intent.created","livemode":false,"created":%d,"data":{"object":{"id":%q,"object":"payment_intent","status":"requires_payment_method","currency":"usd","amount":2500}}}`,
						eventID, managedAccount, time.Now().Unix(), paymentID))
					deliver(false)
				}
				deliverCreated("evt_wrong_checkout_marker", wrongPayment)
				wrong := startChildWithArgs(t, ctx, operatorBin, append(append([]string(nil), resume...), "--stripe-event", "evt_wrong_checkout_marker"), env...)
				expectLine(t, ctx, wrong, "payment outcome unknown")
				if err := <-wrong.done; err == nil || creates.Load() != 1 {
					t.Fatal("a signed event with the wrong readback marker resolved the checkout")
				}
				deliverCreated("evt_delayed_checkout_creation", resumedPayment)
				conflictingList.Store(true)
				conflict := startChildWithArgs(t, ctx, operatorBin, resume, env...)
				expectLine(t, ctx, conflict, "payment outcome unknown")
				if err := <-conflict.done; err == nil || creates.Load() != 1 {
					t.Fatal("a signed event overrode conflicting provider list evidence")
				}
				conflictingList.Store(false)
				candidateUnavailable.Store(true)
				blocked := startChildWithArgs(t, ctx, operatorBin, resume, env...)
				expectLine(t, ctx, blocked, "payment outcome unknown")
				if err := <-blocked.done; err == nil || creates.Load() != 1 {
					t.Fatal("an unavailable signed candidate was mistaken for an unrelated object")
				}
				candidateUnavailable.Store(false)
			}
			first := startChildWithArgs(t, ctx, operatorBin, resume, env...)
			second := startChildWithArgs(t, ctx, operatorBin, resume, env...)
			for _, child := range []*child{first, second} {
				if err := <-child.done; err != nil {
					t.Fatal("same-key recovery failed", err)
				}
			}
			var recovered struct{ Gates, Bound, Attempts int64 }
			if err := database.Raw(`SELECT (SELECT count(*) FROM managed_checkout_replay_gate g JOIN managed_checkout_wire_evidence w USING(purchase_id)
			WHERE g.purchase_id=? AND g.request_sha256=w.request_sha256) AS gates,
			(SELECT count(*) FROM payment_requests WHERE request_key=? AND provider_payment_id=? AND creation_state='provider_confirmed') AS bound,
			(SELECT count(*) FROM payment_attempts WHERE purchase_id=? AND provider_payment_id=?) AS attempts`, purchase, quote.RequestKey, resumedPayment, purchase, resumedPayment).Scan(&recovered).Error; err != nil || recovered.Gates != 1 || recovered.Bound != 1 || recovered.Attempts != 1 || creates.Load() != 1 || searches.Load() != 4 {
				t.Fatalf("same-key replay evidence: %+v create=%d search=%d error=%v", recovered, creates.Load(), searches.Load(), err)
			}
			t.Log("two concurrent recovery processes converged through one original-key create")
			if loseReplayResponse {
				if listReads.Load() != 4 {
					t.Fatalf("automatic event discovery unexpectedly used provider listing %d times", listReads.Load())
				}
				var escalation string
				if err := database.Raw("SELECT reason FROM checkout_reconciliation_escalations WHERE request_key=?", quote.RequestKey).Scan(&escalation).Error; err != nil || escalation != "provider_list_empty" {
					t.Fatalf("durable escalation did not survive recovery: %s %v", escalation, err)
				}
				for range 2 {
					if processed, err := database.ProcessStripeInbox(ctx); !processed || err != nil {
						t.Fatalf("process creation evidence inbox row: done=%t err=%v", processed, err)
					}
				}
				t.Log("automatic discovery of retained signed creation evidence recovered despite a list miss")
			}
		})
	}
	providerState := "requires_payment_method"
	providerDisputeState := "needs_response"
	var providerCaptured, providerRefunded int64
	providerBalanceStatus := "pending"
	failedRefundMode := ""
	refundLateFailure := false
	postCounts := map[string]int{}
	wireDigests := map[string]string{}
	checkoutMarker := fmt.Sprintf("%x", sha256.Sum256([]byte(input.RequestKey)))
	var checkoutTraffic []string
	var checkoutDetailMarkerMismatch bool
	var checkoutSearchVisible bool
	checkoutCaptureMethod := "automatic"
	providerCommits := make(chan string, 4)
	releaseProviderResponse := make(chan struct{}, 4)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Stripe-Account") != "" {
			t.Error("direct-account adapter unexpectedly delegated its account scope")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		providerMu.Lock()
		path := r.URL.Path
		if r.Method == http.MethodPost {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				providerMu.Unlock()
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			wireDigests[path] = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("POST\nhttps://api.stripe.com%s\n%x\n%s",
				r.URL.RequestURI(), sha256.Sum256([]byte(r.Header.Get("Idempotency-Key"))), raw))))
		}
		shouldLose := false
		switch path {
		case "/v1/account":
			providerMu.Unlock()
			json.NewEncoder(w).Encode(map[string]string{"id": managedAccount, "object": "account"})
			return
		case "/v1/disputes/du_pre_grant_fixture":
			status := providerDisputeState
			providerMu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"id": "du_pre_grant_fixture", "object": "dispute",
				"charge": "ch_managed_fixture", "payment_intent": managedPayment, "status": status, "currency": "usd",
				"amount": 1250, "balance_transactions": []map[string]string{{"id": "txn_dispute_hold_fixture"}}})
			return
		case "/v1/balance_transactions/txn_dispute_hold_fixture":
			providerMu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"id": "txn_dispute_hold_fixture", "object": "balance_transaction", "source": "du_pre_grant_fixture",
				"currency": "usd", "status": "pending", "reporting_category": "dispute", "amount": -1250, "fee": 1500, "net": -2750})
			return
		case "/v1/disputes/dp_managed_fixture":
			providerMu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"id": "dp_managed_fixture", "object": "dispute", "charge": "ch_managed_fixture", "payment_intent": managedPayment, "status": "won", "currency": "usd", "amount": 1250})
			return
		case "/v1/disputes/du_after_restoration":
			providerMu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"id": "du_after_restoration", "object": "dispute", "charge": "ch_managed_fixture", "payment_intent": managedPayment, "status": "lost", "currency": "usd", "amount": 1250})
			return
		case "/v1/refunds/re_managed_fixture", "/v1/refunds/re_managed_release":
			failed := refundLateFailure
			providerMu.Unlock()
			id := strings.TrimPrefix(path, "/v1/refunds/")
			v := map[string]any{"id": id, "object": "refund", "status": "succeeded", "charge": "ch_managed_fixture",
				"payment_intent": managedPayment, "amount": 1250, "currency": "usd", "balance_transaction": "txn_" + id}
			if failed && id == "re_managed_fixture" {
				v["status"] = "failed"
				v["failure_balance_transaction"] = "txn_managed_late_failure"
			}
			json.NewEncoder(w).Encode(v)
			return
		case "/v1/balance_transactions/txn_managed_late_failure":
			providerMu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"id": "txn_managed_late_failure", "object": "balance_transaction", "source": "re_managed_fixture",
				"currency": "usd", "amount": 1250, "type": "refund_failure", "reporting_category": "refund_failure", "status": "available"})
			return
		case "/v1/refunds":
			status := providerRefunded
			failure := failedRefundMode
			providerMu.Unlock()
			if r.Method != http.MethodGet || r.URL.Query().Get("charge") != "ch_managed_fixture" || status != 2500 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			refunds := make([]map[string]any, 0, 2)
			for _, id := range []string{"re_managed_fixture", "re_managed_release"} {
				refunds = append(refunds, map[string]any{"id": id, "object": "refund", "status": "succeeded", "charge": "ch_managed_fixture",
					"payment_intent": managedPayment, "amount": 1250, "currency": "usd", "balance_transaction": "txn_" + id})
			}
			if failure != "" {
				failed := map[string]any{"id": "re_settlement_failed", "object": "refund", "status": "failed", "charge": "ch_managed_fixture",
					"payment_intent": managedPayment, "amount": 500, "currency": "usd", "balance_transaction": "txn_failed_refund_debit"}
				if failure != "unpaired" {
					failed["failure_balance_transaction"] = "txn_failed_refund_credit"
				}
				refunds = append(refunds, failed)
			}
			json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": refunds, "has_more": false})
			return
		case "/v1/balance_transactions/txn_managed_capture":
			status := providerBalanceStatus
			providerMu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"id": "txn_managed_capture", "object": "balance_transaction", "source": "ch_managed_fixture",
				"currency": "usd", "amount": 1250, "reporting_category": "charge", "status": status, "available_on": now - 3600})
			return
		case "/v1/balance_transactions/txn_failed_refund_debit", "/v1/balance_transactions/txn_failed_refund_credit":
			failure := failedRefundMode
			providerMu.Unlock()
			id := strings.TrimPrefix(path, "/v1/balance_transactions/")
			status, kind, amount := "available", "refund", -500
			if id == "txn_failed_refund_credit" {
				kind, amount = "refund_failure", 500
				if failure == "pending" {
					status = "pending"
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"id": id, "object": "balance_transaction", "source": "re_settlement_failed",
				"currency": "usd", "amount": amount, "reporting_category": kind, "type": kind, "status": status, "available_on": now - 3600})
			return
		case "/v1/balance_transactions/txn_re_managed_fixture", "/v1/balance_transactions/txn_re_managed_release":
			status := providerBalanceStatus
			providerMu.Unlock()
			id := strings.TrimPrefix(path, "/v1/balance_transactions/")
			category := "refund"
			if id == "txn_re_managed_release" {
				category = "partial_capture_reversal"
			}
			json.NewEncoder(w).Encode(map[string]any{"id": id, "object": "balance_transaction", "source": strings.TrimPrefix(id, "txn_"), "currency": "usd",
				"amount": -1250, "reporting_category": category, "status": status, "available_on": now - 3600})
			return
		case "/v1/charges/ch_managed_fixture":
			captured, refunded := providerCaptured, providerRefunded
			providerMu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"id": "ch_managed_fixture", "livemode": false, "captured": true, "status": "succeeded",
				"payment_intent": managedPayment, "amount_captured": captured, "amount_refunded": refunded, "currency": "usd", "balance_transaction": "txn_managed_capture"})
			return
		case "/v1/payment_intents":
			if r.Method == http.MethodGet {
				checkoutTraffic = append(checkoutTraffic, "list")
				validWindow := r.URL.Query().Get("created[gte]") != "" && r.URL.Query().Get("created[lte]") != ""
				providerMu.Unlock()
				if !validWindow {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"object": "list", "has_more": false, "data": []map[string]any{{
					"id": managedPayment, "object": "payment_intent", "livemode": false, "status": "requires_payment_method", "capture_method": "manual",
					"amount": 2500, "currency": "usd", "created": now, "metadata": map[string]string{"intentguard_request": checkoutMarker},
				}}})
				return
			}
			if r.Method != http.MethodPost || r.ParseForm() != nil || r.PostForm.Get("capture_method") != "manual" ||
				r.PostForm.Get("metadata[intentguard_request]") != checkoutMarker || r.Header.Get("Idempotency-Key") != input.RequestKey {
				providerMu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			postCounts["create"]++
			checkoutTraffic = append(checkoutTraffic, "create")
			shouldLose = true
		case "/v1/payment_intents/search":
			if r.Method != http.MethodGet || r.URL.Query().Get("query") != "metadata['intentguard_request']:'"+checkoutMarker+"'" {
				providerMu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			checkoutTraffic = append(checkoutTraffic, "search")
			data := make([]map[string]any, 0, 1)
			if checkoutSearchVisible && postCounts["create"] > 0 {
				data = append(data, map[string]any{
					"id": managedPayment, "object": "payment_intent", "livemode": false, "status": providerState,
					"capture_method": "manual", "amount": 2500, "currency": "usd", "created": now,
					"metadata": map[string]string{"intentguard_request": checkoutMarker},
				})
			}
			providerMu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"data": data, "has_more": false})
			return
		case "/v1/payment_intents/" + managedPayment:
			checkoutTraffic = append(checkoutTraffic, "retrieve")
		case "/v1/payment_intents/" + managedPayment + "/confirm":
			if r.Method != http.MethodPost || r.Header.Get("Idempotency-Key") != "intentguard-confirm-"+managedPurchase {
				providerMu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			postCounts["confirm"]++
			providerState = "requires_capture"
			shouldLose = true
		case "/v1/payment_intents/" + managedPayment + "/capture":
			if r.Method != http.MethodPost || r.ParseForm() != nil || r.PostForm.Get("amount_to_capture") != "1250" ||
				r.Header.Get("Idempotency-Key") != "intentguard-capture-"+managedPurchase {
				providerMu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			postCounts["capture"]++
			providerState = "succeeded"
			providerCaptured = 1250
			shouldLose = true
		default:
			providerMu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			return
		}
		state, captured, captureMethod := providerState, providerCaptured, checkoutCaptureMethod
		marker := checkoutMarker
		if checkoutDetailMarkerMismatch {
			marker = "unexpected_marker"
		}
		providerMu.Unlock()
		if shouldLose {
			providerCommits <- path
			select {
			case <-releaseProviderResponse:
			case <-ctx.Done():
			}
			return
		}
		payment := map[string]any{"id": managedPayment, "object": "payment_intent", "livemode": false, "status": state,
			"capture_method": captureMethod, "amount": 2500, "amount_received": captured, "currency": "usd", "created": now, "latest_charge": "ch_managed_fixture",
			"client_secret": "synthetic-client-secret-must-not-escape"}
		payment["metadata"] = map[string]string{"intentguard_request": marker}
		if r.URL.Query().Get("expand[]") == "latest_charge" {
			payment["amount_capturable"] = 2500
			payment["latest_charge"] = map[string]any{"id": "ch_managed_fixture", "livemode": false, "payment_intent": managedPayment,
				"currency": "usd", "captured": false, "payment_method_details": map[string]any{
					"type": "card", "card": map[string]any{"capture_before": time.Now().Add(time.Hour).Unix()},
				}}
		}
		json.NewEncoder(w).Encode(payment)
	}))
	defer func() { cancel(); fixture.Close() }()
	sandboxEnv := append(childEnv, "INTENTGUARD_TEST_STRIPE_FIXTURE_URL="+fixture.URL, "STRIPE_TEST_SECRET_KEY=sk_test_local_fixture")
	foreignFixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/account" {
			t.Error("foreign provider received a request beyond account verification")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"id": "acct_ForeignFixture", "object": "account"})
	}))
	defer foreignFixture.Close()
	foreignEnv := append(append([]string(nil), childEnv...), "INTENTGUARD_TEST_STRIPE_FIXTURE_URL="+foreignFixture.URL, "STRIPE_TEST_SECRET_KEY=sk_test_foreign_fixture")
	foreignCheckout := startChildWithArgs(t, ctx, operatorBin, []string{"sandbox-checkout", "--purchase", managedPurchase}, foreignEnv...)
	if err := <-foreignCheckout.done; err == nil {
		t.Fatal("foreign account created a managed checkout")
	}
	if !t.Run("checkout_crash_after_provider_acceptance", func(t *testing.T) {
		args := []string{"sandbox-checkout", "--purchase", managedPurchase}
		assertDispatchBlocked := func(stage string) {
			t.Helper()
			for _, dispatch := range [][]string{
				{"sandbox-payment", "confirm", "--purchase", managedPurchase},
				{"sandbox-payment", "capture", "--purchase", managedPurchase, "--amount", "1250"},
			} {
				child := startChildWithArgs(t, ctx, operatorBin, dispatch, sandboxEnv...)
				if err := <-child.done; err == nil {
					t.Fatalf("%s permitted %s", stage, dispatch[1])
				}
			}
			var dispatches int64
			if err := database.Table("approved_payment_dispatches").Where("purchase_id=?", managedPurchase).Count(&dispatches).Error; err != nil || dispatches != 0 {
				t.Fatalf("%s persisted dispatch authority: count=%d err=%v", stage, dispatches, err)
			}
			providerMu.Lock()
			confirms, captures := postCounts["confirm"], postCounts["capture"]
			providerMu.Unlock()
			if confirms != 0 || captures != 0 {
				t.Fatalf("%s crossed the provider boundary: confirms=%d captures=%d", stage, confirms, captures)
			}
			t.Logf("%s blocked both confirmation and capture with zero provider POSTs", stage)
		}
		prepared := startChildWithArgs(t, ctx, operatorBin, args, append(sandboxEnv, "INTENTGUARD_TEST_CHECKOUT_BARRIER=prepared")...)
		expectLine(t, ctx, prepared, "barrier:prepared")
		killAtBarrier(t, prepared, "after_checkout_prepared_before_claim")
		var preparedOnly bool
		if err := database.Raw(`SELECT checkout_wire_guarded AND creation_state='prepared' AND creation_claimed_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM managed_checkout_wire_evidence WHERE purchase_id=?)
			FROM payment_requests WHERE request_key=?`, managedPurchase, input.RequestKey).Scan(&preparedOnly).Error; err != nil || !preparedOnly {
			t.Fatalf("interrupted checkout did not preserve only its prepared row: %t %v", preparedOnly, err)
		}
		beforeWire := startChildWithArgs(t, ctx, operatorBin, args, append(sandboxEnv, "INTENTGUARD_TEST_CHECKOUT_BARRIER=possibly_sent")...)
		expectLine(t, ctx, beforeWire, "barrier:possibly_sent")
		killAtBarrier(t, beforeWire, "after_creation_claim_before_wire_gate")
		var neverSent bool
		if err := database.Raw(`SELECT checkout_wire_guarded AND creation_state='possibly_sent'
			AND NOT EXISTS (SELECT 1 FROM managed_checkout_wire_evidence WHERE purchase_id=?)
			FROM payment_requests WHERE request_key=?`, managedPurchase, input.RequestKey).Scan(&neverSent).Error; err != nil || !neverSent {
			t.Fatalf("could not prove that the interrupted checkout was unsent: %t %v", neverSent, err)
		}
		checkout := startChildWithArgs(t, ctx, operatorBin, args, sandboxEnv...)
		select {
		case committed := <-providerCommits:
			if committed != "/v1/payment_intents" {
				t.Fatalf("unexpected provider operation %s", committed)
			}
		case err := <-checkout.done:
			var output []string
			for line := range checkout.lines {
				output = append(output, line)
			}
			t.Fatalf("checkout exited before reaching the provider fixture: %v\n%s", err, strings.Join(output, "\n"))
		case <-ctx.Done():
			t.Fatal("provider fixture never accepted checkout")
		}
		killAtBarrier(t, checkout, "after_provider_create_before_response")
		releaseProviderResponse <- struct{}{}
		assertDispatchBlocked("accepted creation with lost response")

		for _, reason := range []string{"search index miss", "retrieved capture method mismatch"} {
			restarted := startChildWithArgs(t, ctx, operatorBin, args, sandboxEnv...)
			if err := <-restarted.done; err == nil {
				t.Fatalf("checkout accepted %s", reason)
			}
			var unresolved bool
			if err := database.Raw(`SELECT creation_state='provider_inconclusive' AND provider_payment_id IS NULL
				FROM payment_requests WHERE request_key=?`, input.RequestKey).Scan(&unresolved).Error; err != nil || !unresolved {
				t.Fatalf("%s bound a payment or lost the unresolved request: %v", reason, err)
			}
			providerMu.Lock()
			checkoutSearchVisible = true
			providerMu.Unlock()
		}
		providerMu.Lock()
		checkoutCaptureMethod = "manual"
		checkoutSearchVisible = false
		checkoutDetailMarkerMismatch = true
		providerMu.Unlock()
		if err := database.Exec("UPDATE intents SET expires_at=clock_timestamp()-interval '1 second' WHERE id=?", managedIntent).Error; err != nil {
			t.Fatal(err)
		}
		readOnlyArgs := append(append([]string(nil), args...), "--reconcile-only")
		changed := startChildWithArgs(t, ctx, operatorBin, readOnlyArgs, sandboxEnv...)
		if err := <-changed.done; err == nil {
			t.Fatal("reconciliation accepted a changed provider request marker")
		}
		providerMu.Lock()
		checkoutDetailMarkerMismatch = false
		providerMu.Unlock()
		uncommittedBinding := startChildWithArgs(t, ctx, operatorBin, readOnlyArgs, append(sandboxEnv, "INTENTGUARD_TEST_CHECKOUT_BARRIER=before_provider_binding_commit")...)
		expectLine(t, ctx, uncommittedBinding, "barrier:before_provider_binding_commit")
		assertDispatchBlocked("uncommitted provider binding")
		killAtBarrier(t, uncommittedBinding, "before_provider_binding_commit")
		boundOnly := startChildWithArgs(t, ctx, operatorBin, readOnlyArgs, append(sandboxEnv, "INTENTGUARD_TEST_CHECKOUT_BARRIER=after_provider_binding_before_attempt")...)
		expectLine(t, ctx, boundOnly, "barrier:after_provider_binding_before_attempt")
		var checkpoint struct{ Binding, Attempt int64 }
		if err := database.Raw(`SELECT (SELECT count(*) FROM payment_requests WHERE request_key=? AND provider_payment_id=? AND creation_state='provider_confirmed') AS binding,
			(SELECT count(*) FROM payment_attempts WHERE purchase_id=?) AS attempt`, input.RequestKey, managedPayment, managedPurchase).Scan(&checkpoint).Error; err != nil || checkpoint.Binding != 1 || checkpoint.Attempt != 0 {
			t.Fatalf("provider binding crash boundary: %+v %v", checkpoint, err)
		}
		killAtBarrier(t, boundOnly, "after_provider_binding_before_attempt")
		assertDispatchBlocked("committed provider binding without attempt")
		uncommittedAttempt := startChildWithArgs(t, ctx, operatorBin, readOnlyArgs, append(sandboxEnv, "INTENTGUARD_TEST_CHECKOUT_BARRIER=before_attempt_commit")...)
		expectLine(t, ctx, uncommittedAttempt, "barrier:before_attempt_commit")
		assertDispatchBlocked("uncommitted attempt")
		killAtBarrier(t, uncommittedAttempt, "before_attempt_commit")
		persisted := startChildWithArgs(t, ctx, operatorBin, readOnlyArgs, append(sandboxEnv, "INTENTGUARD_TEST_CHECKOUT_BARRIER=after_attempt_persistence")...)
		expectLine(t, ctx, persisted, "barrier:after_attempt_persistence")
		if err := database.Raw("SELECT count(*) FROM payment_attempts WHERE purchase_id=? AND provider_payment_id=?", managedPurchase, managedPayment).Scan(&checkpoint.Attempt).Error; err != nil || checkpoint.Attempt != 1 {
			t.Fatalf("attempt persistence was not durable before exit: %d %v", checkpoint.Attempt, err)
		}
		killAtBarrier(t, persisted, "after_attempt_persistence")
		resumed := startChildWithArgs(t, ctx, operatorBin, args, sandboxEnv...)
		if err := <-resumed.done; err != nil {
			t.Fatal("managed checkout did not recover the accepted payment", err)
		}
		seenResult := false
		for line := range resumed.lines {
			if strings.Contains(line, "synthetic-client-secret-must-not-escape") || strings.Contains(line, "client_secret") {
				t.Fatal("checkout output exposed a provider client secret")
			}
			seenResult = seenResult || strings.Contains(line, managedPayment)
		}
		if !seenResult {
			t.Fatal("checkout did not return the bound provider identifier")
		}
		providerMu.Lock()
		traffic := strings.Join(checkoutTraffic, ",")
		providerMu.Unlock()
		if traffic != "create,search,search,retrieve,list,retrieve,list,retrieve,list,retrieve,retrieve,retrieve,retrieve" {
			t.Fatalf("unexpected checkout provider traffic: %s", traffic)
		}
		var evidence struct {
			Phases, PaymentID string
		}
		if err := database.Raw(`SELECT string_agg(e.phase, ',' ORDER BY e.sequence) AS phases,
			r.provider_payment_id AS payment_id FROM payment_requests r JOIN checkout_creation_evidence e USING(request_key)
			WHERE r.request_key=? GROUP BY r.provider_payment_id`, input.RequestKey).Scan(&evidence).Error; err != nil ||
			evidence.Phases != "prepared,possibly_sent,provider_inconclusive,reconciled,provider_confirmed" || evidence.PaymentID != managedPayment {
			t.Fatalf("checkout recovery evidence: %+v %v", evidence, err)
		}
		t.Logf("provider traffic=%s; durable phases=%s; recovered original payment after expiry=%s", traffic, evidence.Phases, evidence.PaymentID)
		if err := database.Exec("UPDATE intents SET expires_at=clock_timestamp()+interval '1 hour' WHERE id=?", managedIntent).Error; err != nil {
			t.Fatal(err)
		}
	}) {
		return
	}
	for _, operation := range []string{"confirm", "capture"} {
		args := []string{"sandbox-payment", operation, "--purchase", managedPurchase}
		if operation == "capture" {
			args = append(args, "--amount", "1250")
		}
		foreign := startChildWithArgs(t, ctx, operatorBin, args, foreignEnv...)
		if err := <-foreign.done; err == nil {
			t.Fatalf("foreign account passed %s", operation)
		}
		for _, phase := range []struct {
			name              string
			dispatches, gates int64
		}{{"before_lock", 0, 0}, {"before_dispatch_prepare_commit", 0, 0}, {"after_prepare", 1, 0}, {"after_transport_journal", 1, 1}} {
			stopped := startChildWithArgs(t, ctx, operatorBin, args, append(sandboxEnv, "INTENTGUARD_TEST_DISPATCH_BARRIER="+phase.name)...)
			expectLine(t, ctx, stopped, "barrier:"+phase.name)
			killAtBarrier(t, stopped, operation+":"+phase.name)
			var seen struct{ Dispatches, Gates, Written int64 }
			if err := database.Raw(`SELECT (SELECT count(*) FROM approved_payment_dispatches WHERE purchase_id=? AND operation=?) AS dispatches,
				count(*) FILTER (WHERE phase='transport_gate') AS gates, count(*) FILTER (WHERE phase='request_written') AS written
				FROM payment_dispatch_expiry_journal WHERE purchase_id=? AND operation=?`, managedPurchase, operation, managedPurchase, operation).Scan(&seen).Error; err != nil || seen.Dispatches != phase.dispatches || seen.Gates != phase.gates || seen.Written != 0 {
				t.Fatalf("%s at %s persisted unexpected evidence: %+v %v", operation, phase.name, seen, err)
			}
		}
		setExpiry := func(expired bool) {
			t.Helper()
			shift := "1 hour"
			if expired {
				shift = "-1 second"
			}
			if err := database.Exec("UPDATE intents SET expires_at=clock_timestamp()+CAST(? AS interval) WHERE id=?", shift, managedIntent).Error; err != nil {
				t.Fatal(err)
			}
		}
		beforeSend := startChildWithArgs(t, ctx, operatorBin, args, append(sandboxEnv, "INTENTGUARD_TEST_STRIPE_BEFORE_POST=1")...)
		expectLine(t, ctx, beforeSend, "barrier:before_stripe_post")
		killAtBarrier(t, beforeSend, "before_stripe_post_"+operation)
		setExpiry(true)
		expired := startChildWithArgs(t, ctx, operatorBin, args, sandboxEnv...)
		if err := <-expired.done; err == nil {
			t.Fatalf("expired unsent %s dispatched after restart", operation)
		}
		providerMu.Lock()
		beforePosts := postCounts[operation]
		providerMu.Unlock()
		if beforePosts != 0 {
			t.Fatalf("expired %s sent %d POSTs", operation, beforePosts)
		}
		setExpiry(false)
		interrupted := startChildWithArgs(t, ctx, operatorBin, args, sandboxEnv...)
		select {
		case committed := <-providerCommits:
			if !strings.HasSuffix(committed, "/"+operation) {
				t.Fatalf("unexpected provider operation %s", committed)
			}
		case <-ctx.Done():
			t.Fatalf("provider fixture never committed %s", operation)
		}
		killAtBarrier(t, interrupted, "after_provider_"+operation+"_before_response")
		releaseProviderResponse <- struct{}{}
		var dispatches int64
		if err := database.Table("approved_payment_dispatches").Where("purchase_id=? AND operation=?", managedPurchase, operation).Count(&dispatches).Error; err != nil || dispatches != 1 {
			t.Fatalf("%s dispatch was not durable: %d %v", operation, dispatches, err)
		}
		setExpiry(true)
		resumed := startChildWithArgs(t, ctx, operatorBin, args, sandboxEnv...)
		if err := <-resumed.done; err != nil {
			t.Fatalf("recover %s after provider response loss: %v", operation, err)
		}
		providerMu.Lock()
		posts := postCounts[operation]
		providerMu.Unlock()
		if posts != 1 {
			t.Fatalf("recovery replayed %s at provider: %d", operation, posts)
		}
		var journal struct{ Gates, Written, Keys int64 }
		if err := database.Raw(`SELECT count(*) FILTER (WHERE phase='transport_gate') AS gates,
			count(*) FILTER (WHERE phase='request_written') AS written,count(DISTINCT request_key) AS keys
			FROM payment_dispatch_expiry_journal WHERE purchase_id=? AND operation=?`, managedPurchase, operation).Scan(&journal).Error; err != nil || journal.Gates != 3 || journal.Written != 1 || journal.Keys != 1 {
			t.Fatalf("wrong dispatch journal after restart: %+v %v", journal, err)
		}
		if operation == "confirm" {
			setExpiry(false)
		}
		t.Logf("managed provider fixture operation=%s durable_dispatch=%d posts=%d", operation, dispatches, posts)
	}
	t.Run("transport_provenance_survives_response_loss", func(t *testing.T) {
		var checkoutDigest string
		if err := database.Raw(`SELECT encode(request_sha256,'hex') FROM managed_checkout_wire_evidence WHERE purchase_id=?`, managedPurchase).Scan(&checkoutDigest).Error; err != nil {
			t.Fatal(err)
		}
		providerMu.Lock()
		wantCheckout := wireDigests["/v1/payment_intents"]
		providerMu.Unlock()
		if checkoutDigest == "" || checkoutDigest != wantCheckout {
			t.Fatalf("checkout request digests disagree: PostgreSQL %q, receiver %q", checkoutDigest, wantCheckout)
		}
		for _, operation := range []string{"confirm", "capture"} {
			var wireDigest string
			if err := database.Raw(`SELECT g.transport_provenance->>'wire_request_sha256' FROM payment_dispatch_expiry_journal g
				JOIN payment_dispatch_expiry_journal w ON w.attempt_id=g.attempt_id AND w.phase='request_written'
				WHERE g.purchase_id=? AND g.operation=? AND g.phase='transport_gate'`, managedPurchase, operation).Scan(&wireDigest).Error; err != nil {
				t.Fatal(err)
			}
			providerMu.Lock()
			want := wireDigests["/v1/payment_intents/"+managedPayment+"/"+operation]
			providerMu.Unlock()
			if wireDigest == "" || wireDigest != want {
				t.Fatalf("%s request digests disagree: PostgreSQL %q, receiver %q", operation, wireDigest, want)
			}
			t.Logf("%s request digest matched independently: %s", operation, wireDigest)
		}
		t.Logf("create request digest matched independently: %s", checkoutDigest)
	})
	expiryTrace, err := database.DispatchExpiryTrace(ctx, managedPurchase)
	if err != nil {
		t.Fatal(err)
	}
	if err := trace.VerifyChain(expiryTrace); err != nil {
		t.Fatal(err)
	}
	findings := invariants.NewBND06().Check(expiryTrace, invariants.CheckContext{})
	if len(findings) != 4 {
		t.Fatalf("expected four pre-send crash gates without wire evidence: %+v", findings)
	}
	for _, finding := range findings {
		if finding.Severity != "indeterminate" {
			t.Fatalf("unexpected dispatch finding: %+v", finding)
		}
	}
	if findings := invariants.NewLCY15().Check(expiryTrace, invariants.CheckContext{}); len(findings) != 0 {
		t.Fatalf("written capture did not match its retained card authorization: %+v", findings)
	}
	managedEnv := append(sandboxEnv, "INTENTGUARD_TEST_LEGACY_FIXTURES=0")
	transition := func(label string, before, after func()) {
		t.Helper()
		deliver(false)
		first := startChild(t, ctx, workerBin, append(managedEnv, "INTENTGUARD_TEST_BARRIER=before_commit")...)
		expectLine(t, ctx, first, "barrier:before_commit")
		before()
		killAtBarrier(t, first, label+":before_commit")
		deliver(false)
		second := startChild(t, ctx, workerBin, append(managedEnv, "INTENTGUARD_TEST_BARRIER=after_commit")...)
		expectLine(t, ctx, second, "barrier:after_commit")
		after()
		killAtBarrier(t, second, label+":after_commit")
		// Replay the same signed evidence after the committed worker has died.
		deliver(false)
		restarted := startChild(t, ctx, workerBin, append(managedEnv, "INTENTGUARD_TEST_BARRIER=claim_skipped")...)
		expectLine(t, ctx, restarted, "barrier:claim_skipped")
		var event struct{ ID string }
		if err := json.Unmarshal(body, &event); err != nil {
			t.Fatal(err)
		}
		var observed struct{ Deliveries, Applications int64 }
		if err := database.Raw(`SELECT count(*) AS deliveries,COALESCE(sum(i.attempt_count),0) AS applications
			FROM inbox i JOIN provider_events e ON e.id=i.provider_event_id
			WHERE e.provider='stripe' AND e.provider_event_id=?`, event.ID).Scan(&observed).Error; err != nil || observed.Deliveries != 1 || observed.Applications != 1 {
			t.Fatalf("%s replay changed durable application count: %+v %v", label, observed, err)
		}
		after()
		killAtBarrier(t, restarted, label+":duplicate_skipped_after_restart")
	}
	checkManaged := func(wantState string, net, receipts, stock, active int64, wantQuiescent bool) {
		t.Helper()
		seen, err := database.ObservePurchaseQuiescence(ctx, managedPurchase)
		if err != nil || seen.State != wantState || seen.NetMinor != net || seen.Receipts != receipts || seen.Satisfied() != wantQuiescent {
			t.Fatalf("managed purchase: %+v %v", seen, err)
		}
		var effects struct{ Available, Active int64 }
		if err := database.Raw(`
            SELECT available,(SELECT count(*) FROM active_local_entitlements WHERE purchase_id=?) AS active
            FROM sandbox_inventory WHERE merchant_id=?
        `, managedPurchase, managedMerchant).Scan(&effects).Error; err != nil || effects.Available != stock || effects.Active != active {
			t.Fatalf("managed stock or entitlement: %+v %v", effects, err)
		}
		t.Logf("managed state=%s net=%d receipts=%d stock=%d active=%d quiescent=%v", seen.State, net, receipts, stock, active, seen.Satisfied())
	}
	if err := database.EnableExternalFulfillment(ctx, managedPurchase); err != nil {
		t.Fatal(err)
	}
	destinationSchema := "ig_destination_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := admin.Exec("CREATE SCHEMA " + destinationSchema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		connection, err := db.New(cfg)
		if err != nil {
			t.Error("could not clean up destination schema")
			return
		}
		defer connection.Close()
		if err := connection.Exec("DROP SCHEMA " + destinationSchema + " CASCADE").Error; err != nil {
			t.Error(err)
		}
	})
	destinationDSN := strings.Replace(dsn, schema, destinationSchema, 1)
	fulfillmentEnv := append(childEnv, "INTENTGUARD_REFERENCE_FULFILLMENT_DSN="+destinationDSN,
		"INTENTGUARD_REFERENCE_FULFILLMENT_TOKEN="+token, "INTENTGUARD_REFERENCE_FULFILLMENT_PORT=0")
	startFulfillment := func() (*child, string) {
		child := startChild(t, ctx, fulfillmentBin, fulfillmentEnv...)
		return child, "http://" + expectLine(t, ctx, child, "reference fulfillment listening on ")
	}
	fulfillment, fulfillmentURL := startFulfillment()
	unauthorized, err := effecthttp.NewFulfillmentClient(fulfillmentURL, token)
	if err != nil {
		t.Fatal(err)
	}
	if err := unauthorized.Apply(ctx, "fulfillment:grant:"+managedPurchase, managedPurchase, "grant"); err == nil {
		t.Fatal("destination accepted an authenticated grant before capture settlement")
	}
	if seen, err := unauthorized.Observe(ctx, "fulfillment:grant:"+managedPurchase, managedPurchase, "grant"); err != nil || seen.Applied || seen.Granted {
		t.Fatalf("rejected destination grant left an effect: %+v %v", seen, err)
	}
	checkExternal := func(operation string, applied, active, reversed bool) {
		t.Helper()
		client, err := effecthttp.NewFulfillmentClient(fulfillmentURL, token)
		if err != nil {
			t.Fatal(err)
		}
		key := "fulfillment:" + operation + ":" + managedPurchase
		seen, err := client.Observe(ctx, key, managedPurchase, operation)
		if err != nil || seen.Applied != applied || seen.Active != active || seen.Reversed != reversed {
			t.Fatalf("independent fulfillment evidence: %+v %v", seen, err)
		}
	}
	processExternal := func(boundary string) *child {
		t.Helper()
		child := startChild(t, ctx, workerBin, append(managedEnv, "INTENTGUARD_REFERENCE_FULFILLMENT_URL="+fulfillmentURL,
			"INTENTGUARD_REFERENCE_FULFILLMENT_TOKEN="+token, "INTENTGUARD_TEST_EXTERNAL_FULFILLMENT_BARRIER="+boundary)...)
		expectLine(t, ctx, child, "barrier:"+boundary)
		return child
	}

	providerMu.Lock()
	creates := postCounts["create"]
	providerMu.Unlock()
	if creates != 1 {
		t.Fatalf("foreign checkout reached Stripe: total create requests=%d", creates)
	}
	dedicated := startChild(t, ctx, merchantBin, append(childEnv, "INTENTGUARD_TEST_EPHEMERAL_PORT=1", "INTENTGUARD_STRIPE_WEBHOOK_DIRECT_ACCOUNT="+managedAccount)...)
	address = expectLine(t, ctx, dedicated, "listening on ")
	accountless := fmt.Sprintf(`"object":"event","id":"evt_managed_capture","type":"payment_intent.succeeded","livemode":false,"created":%d,"data":{"object":{"id":"%s","object":"payment_intent","status":"succeeded","amount_received":1250,"currency":"usd","latest_charge":"ch_managed_fixture"}}}`, now, managedPayment)
	body = []byte(`{"account":"acct_ForeignFixture",` + accountless)
	if status := send(); status != http.StatusBadRequest {
		t.Fatalf("dedicated receiver accepted foreign signed event: HTTP %d", status)
	}
	var foreignRows int64
	if err := database.Table("provider_events").Where("provider_event_id='evt_managed_capture'").Count(&foreignRows).Error; err != nil || foreignRows != 0 {
		t.Fatalf("foreign webhook persisted: %d %v", foreignRows, err)
	}
	body = []byte(`{` + accountless)
	transition("managed_partial_capture",
		func() {
			checkManaged("pending", 0, 0, 0, 0, false)
			checkBudget(2500, 0)
			var count int64
			if err := database.Table("single_use_capture_consumption").Where("intent_id=?", managedIntent).Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("uncommitted consumption: %d %v", count, err)
			}
		},
		func() {
			checkManaged("succeeded", 1250, 1, 1, 1, false)
			checkBudget(0, 1250)
			events, err := database.SingleUseCaptureTrace(ctx, managedIntent)
			if err != nil || len(events) != 1 {
				t.Fatalf("consumption trace: %d %v", len(events), err)
			}
			if err := trace.VerifyChain(events); err != nil {
				t.Fatal(err)
			}
			if findings := invariants.NewBND07().Check(events, invariants.CheckContext{}); len(findings) != 0 {
				t.Fatalf("consumption findings: %+v", findings)
			}
		})
	var bound int64
	if err := database.Table("provider_events").Where("provider_event_id='evt_managed_capture' AND stripe_account_id=? AND verified_signature", managedAccount).Count(&bound).Error; err != nil || bound != 1 {
		t.Fatalf("direct account not persisted on account-less webhook: %d %v", bound, err)
	}
	checkExternal("grant", false, false, false)
	grantKey := "fulfillment:grant:" + managedPurchase
	if !t.Run("pending_and_open_disputes_block_external_grant", func(t *testing.T) {
		dispute := func(id, eventType, status string) {
			t.Helper()
			body = []byte(fmt.Sprintf(`{"object":"event","id":%q,"account":%q,"type":%q,"livemode":false,"created":%d,
				"data":{"object":{"id":"du_pre_grant_fixture","object":"dispute","status":%q,"charge":"ch_managed_fixture","payment_intent":%q,"amount":1250,"currency":"usd"}}}`,
				id, managedAccount, eventType, now, status, managedPayment))
			if got := send(); got != http.StatusNoContent {
				t.Fatalf("signed dispute request: HTTP %d", got)
			}
		}
		process := func() {
			t.Helper()
			if applied, err := database.ProcessStripeInbox(ctx); err != nil || !applied {
				t.Fatalf("process dispute: applied=%v err=%v", applied, err)
			}
		}
		dispute("evt_dispute_before_grant", "charge.dispute.created", "needs_response")
		for _, phase := range []string{"queued", "processed"} {
			if err := unauthorized.Apply(ctx, grantKey, managedPurchase, "grant"); err == nil {
				t.Fatalf("%s dispute allowed an external grant", phase)
			}
			checkExternal("grant", false, false, false)
			if phase == "queued" {
				process()
			}
		}
		for range 2 {
			reconcile := startChildWithArgs(t, ctx, operatorBin, []string{"sandbox-payment", "reconcile-dispute", "--dispute", "du_pre_grant_fixture"}, sandboxEnv...)
			expectLine(t, ctx, reconcile, `"BalanceCount":1`)
			if err := <-reconcile.done; err != nil {
				t.Fatal(err)
			}
		}
		if got := send(); got != http.StatusNoContent {
			t.Fatalf("duplicate dispute acknowledgment: HTTP %d", got)
		}
		var seen struct {
			Finances, Postings, Attempts, Duplicates int64
		}
		if err := database.Raw(`SELECT
			(SELECT count(*) FROM stripe_dispute_balance_entries WHERE dispute_id='du_pre_grant_fixture'
				AND amount_minor=-1250 AND fee_minor=1500 AND net_minor=-2750) AS finances,
			(SELECT count(*) FROM ledger_entries WHERE purchase_id=?) AS postings,
			i.attempt_count AS attempts,e.duplicate_deliveries AS duplicates
			FROM provider_events e JOIN inbox i ON i.provider_event_id=e.id WHERE e.provider_event_id='evt_dispute_before_grant'`,
			managedPurchase).Scan(&seen).Error; err != nil || seen.Finances != 1 || seen.Postings != 1 || seen.Attempts != 1 || seen.Duplicates != 1 {
			t.Fatalf("duplicate synthetic dispute changed financial or inbox evidence: %+v %v", seen, err)
		}
		evidence, err := database.DisputeHoldTrace(ctx, managedPurchase)
		if err != nil || len(evidence) != 1 {
			t.Fatalf("local dispute trace: %v, count=%d", err, len(evidence))
		}
		if err := trace.VerifyChain(evidence); err != nil {
			t.Fatal(err)
		}
		if findings := invariants.NewLCY16().Check(evidence, invariants.CheckContext{}); len(findings) != 0 {
			t.Fatalf("verified local hold did not match financial evidence: %+v", findings)
		}
		t.Logf("local dispute: one authenticated fixture debit, %d capture posting, %d application and %d duplicate", seen.Postings, seen.Attempts, seen.Duplicates)
		for _, stage := range []string{"under_review", "appeal_needs_response", "appeal_under_review"} {
			providerMu.Lock()
			providerDisputeState = stage
			providerMu.Unlock()
			id := "evt_fixture_" + stage
			dispute(id, "charge.dispute.updated", stage)
			for _, boundary := range []string{"before_commit", "after_commit"} {
				process := startChild(t, ctx, workerBin, append(managedEnv, "INTENTGUARD_TEST_BARRIER="+boundary)...)
				expectLine(t, ctx, process, "barrier:"+boundary)
				if allowed, err := database.ExternalGrantAuthorized(ctx, grantKey, managedPurchase); err != nil || allowed {
					t.Fatalf("synthetic %s permitted an external grant at %s: %v %v", stage, boundary, allowed, err)
				}
				killAtBarrier(t, process, "synthetic_"+stage+"_"+boundary)
			}
			if got := send(); got != http.StatusNoContent {
				t.Fatalf("synthetic appeal replay acknowledgment: HTTP %d", got)
			}
			var evidence int64
			if err := database.Raw("SELECT count(*) FROM provider_events e JOIN inbox i ON i.provider_event_id=e.id JOIN stripe_disputes s ON s.dispute_id=e.provider_object_id WHERE e.provider_event_id=? AND e.verified_signature AND e.duplicate_deliveries=1 AND i.processing_state='processed' AND i.attempt_count=1 AND s.status=?", id, stage).Scan(&evidence).Error; err != nil || evidence != 1 {
				t.Fatalf("synthetic %s did not survive restart and replay: %d %v", stage, evidence, err)
			}
		}
		providerMu.Lock()
		providerDisputeState = "won"
		providerMu.Unlock()
		dispute("evt_dispute_won_before_grant", "charge.dispute.closed", "won")
		before := startChild(t, ctx, workerBin, append(managedEnv, "INTENTGUARD_TEST_BARRIER=before_commit")...)
		expectLine(t, ctx, before, "barrier:before_commit")
		if allowed, err := database.ExternalGrantAuthorized(ctx, grantKey, managedPurchase); err != nil || allowed {
			t.Fatalf("uncommitted decision released grant authorization: %v %v", allowed, err)
		}
		killAtBarrier(t, before, "before_verified_dispute_close_commit")
		after := startChild(t, ctx, workerBin, append(managedEnv, "INTENTGUARD_TEST_BARRIER=after_commit")...)
		expectLine(t, ctx, after, "barrier:after_commit")
		killAtBarrier(t, after, "after_verified_dispute_close_commit")
		if allowed, err := database.ExternalGrantAuthorized(ctx, grantKey, managedPurchase); err != nil || !allowed {
			t.Fatalf("winning the dispute did not release pending grant authorization: %v %v", allowed, err)
		}
		var observed int64
		if err := database.Raw(`SELECT count(*) FROM dispute_terminal_observations o JOIN provider_events e ON e.id=o.provider_event_id
			JOIN inbox i ON i.provider_event_id=e.id WHERE e.provider_event_id='evt_dispute_won_before_grant' AND o.provider_status='won'
			AND i.processing_state='processed' AND i.attempt_count=1`).Scan(&observed).Error; err != nil || observed != 1 {
			t.Fatalf("restarted worker lost or duplicated authenticated close evidence: %d %v", observed, err)
		}
	}) {
		return
	}
	// Inject a persisted false completion with a recovery window already
	// elapsed. Restarted workers must escalate without issuing a grant.
	if err := database.Exec(`UPDATE external_fulfillment_jobs SET state='completed',next_attempt_at=now(),
		created_at=now()-interval '2 hours',recovery_deadline_at=now()-interval '1 hour' WHERE effect_key=?`, grantKey).Error; err != nil {
		t.Fatal(err)
	}
	checkManaged("succeeded", 1250, 1, 1, 1, false)
	escalated := processExternal("after_external_fulfillment_commit")
	killAtBarrier(t, escalated, "missing_completed_grant_deadline")
	checkExternal("grant", false, false, false)
	var expired struct {
		State, RecoveryReason string
		Attempts              int
	}
	if err := database.Raw(`SELECT state,recovery_reason,attempts FROM external_fulfillment_jobs WHERE effect_key=?`, grantKey).Scan(&expired).Error; err != nil || expired.State != "failed" || expired.RecoveryReason != "recovery_deadline_exceeded" || expired.Attempts != 0 {
		t.Fatalf("expired false completion was not escalated without dispatch: %+v %v", expired, err)
	}
	var mismatches int64
	if err := database.Table("external_fulfillment_observations").Where("effect_key=? AND status='needs_review' AND reason='completed_destination_mismatch' AND NOT destination_applied", grantKey).Count(&mismatches).Error; err != nil || mismatches != 1 {
		t.Fatalf("missing completed grant did not leave durable mismatch evidence: %d %v", mismatches, err)
	}
	// Set up the equivalent injected mismatch inside its recovery window.
	if err := database.Exec(`UPDATE external_fulfillment_jobs SET state='completed',next_attempt_at=now(),
		created_at=now(),recovery_deadline_at=now()+interval '5 minutes' WHERE effect_key=?`, grantKey).Error; err != nil {
		t.Fatal(err)
	}
	actualDestinationURL := fulfillmentURL
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unavailable.Close()
	fulfillmentURL = unavailable.URL
	delayed := processExternal("after_external_fulfillment_commit")
	killAtBarrier(t, delayed, "destination_lookup_delayed")
	var scheduled bool
	if err := database.Raw(`SELECT state='queued' AND attempts=0 AND next_attempt_at<recovery_deadline_at
		AND destination_verified_at IS NULL AND recovery_reason='destination_unavailable'
		FROM external_fulfillment_jobs WHERE effect_key=?`, grantKey).Scan(&scheduled).Error; err != nil || !scheduled {
		t.Fatalf("unavailable destination did not leave a durable scheduled retry: %v", err)
	}
	if err := database.Exec(`UPDATE external_fulfillment_jobs SET next_attempt_at=now() WHERE effect_key=?`, grantKey).Error; err != nil {
		t.Fatal(err)
	}
	proxyTarget, err := url.Parse(actualDestinationURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(proxyTarget)
	var responsesLost atomic.Int64
	proxy.ModifyResponse = func(response *http.Response) error {
		if response.Request.Method == http.MethodPost && response.StatusCode == http.StatusNoContent {
			responsesLost.Add(1)
			return fmt.Errorf("injected response loss after destination commit")
		}
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) }
	loss := httptest.NewServer(proxy)
	defer loss.Close()
	fulfillmentURL = loss.URL
	interruptedGrant := processExternal("before_external_fulfillment_commit")
	fulfillmentURL = actualDestinationURL
	if responsesLost.Load() != 1 {
		t.Fatalf("expected one discarded grant response: %d", responsesLost.Load())
	}
	checkExternal("grant", true, true, false)
	killAtBarrier(t, interruptedGrant, "external_grant_before_worker_commit")
	killAtBarrier(t, fulfillment, "external_destination_after_grant_commit")
	fulfillment, fulfillmentURL = startFulfillment()
	checkExternal("grant", true, true, false)
	recoveredGrant := processExternal("after_external_fulfillment_commit")
	killAtBarrier(t, recoveredGrant, "external_grant_after_worker_commit")
	checkManaged("succeeded", 1250, 1, 1, 1, true)
	checkExternal("grant", true, true, false)
	var verifiedByDeadline bool
	if err := database.Raw(`SELECT state='completed' AND destination_verified_at <= recovery_deadline_at
		FROM external_fulfillment_jobs WHERE effect_key=?`, grantKey).Scan(&verifiedByDeadline).Error; err != nil || !verifiedByDeadline {
		t.Fatalf("recovered grant has no durable verification within its window: %v", err)
	}
	destinationConfig := *cfg
	destinationConfig.Database.DSN = destinationDSN
	destinationDB, err := db.New(&destinationConfig)
	if err != nil {
		t.Fatal("could not query independent fulfillment storage")
	}
	defer destinationDB.Close()
	var destinationCounts struct{ GrantRows, Entitlements int64 }
	if err := destinationDB.Raw(`SELECT
		(SELECT count(*) FROM fulfillment_destination_inbox WHERE effect_key=? AND purchase_id=? AND operation='grant') AS grant_rows,
		(SELECT count(*) FROM fulfillment_destination_entitlements WHERE purchase_id=? AND granted_at IS NOT NULL) AS entitlements`, grantKey, managedPurchase, managedPurchase).Scan(&destinationCounts).Error; err != nil || destinationCounts.GrantRows != 1 || destinationCounts.Entitlements != 1 {
		t.Fatalf("destination did not record exactly one effect: %+v %v", destinationCounts, err)
	}
	t.Run("quiescence_rejects_missing_grant", func(t *testing.T) {
		tx := database.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		defer tx.Rollback()
		for _, statement := range []string{"DELETE FROM local_entitlement_items WHERE purchase_id=?", "DELETE FROM local_entitlements WHERE purchase_id=?"} {
			if err := tx.Exec(statement, managedPurchase).Error; err != nil {
				t.Fatal(err)
			}
		}
		seen, err := (&db.DB{DB: tx}).ObservePurchaseQuiescence(ctx, managedPurchase)
		if err != nil || seen.Receipts != 1 || seen.EntitlementGrants != 0 || seen.Satisfied() {
			t.Fatalf("receipt without a grant was treated as converged: %+v %v", seen, err)
		}
	})
	body = []byte(fmt.Sprintf(`{"object":"event","id":"evt_managed_dispute","account":"%s","type":"charge.dispute.created","livemode":false,"created":%d,"data":{"object":{"id":"dp_managed_fixture","object":"dispute","status":"needs_response","charge":"ch_managed_fixture","payment_intent":"%s","amount":1250,"currency":"usd"}}}`, managedAccount, now, managedPayment))
	transition("managed_dispute",
		func() { checkManaged("succeeded", 1250, 1, 1, 0, false) },
		func() { checkManaged("succeeded", 1250, 1, 1, 0, false) })
	body = []byte(fmt.Sprintf(`{"object":"event","id":"evt_managed_release","account":"%s","type":"refund.updated","livemode":false,"created":%d,"data":{"object":{"id":"re_managed_release","object":"refund","status":"succeeded","charge":"ch_managed_fixture","payment_intent":"%s","amount":1250,"currency":"usd"}}}`, managedAccount, now, managedPayment))
	transition("managed_reversal", func() { checkManaged("succeeded", 1250, 1, 1, 0, false) }, func() { checkManaged("succeeded", 1250, 1, 1, 0, false) })
	body = []byte(fmt.Sprintf(`{"object":"event","id":"evt_managed_refund","account":"%s","type":"refund.created","livemode":false,"created":%d,"data":{"object":{"id":"re_managed_fixture","object":"refund","status":"succeeded","charge":"ch_managed_fixture","payment_intent":"%s","amount":1250,"currency":"usd"}}}`, managedAccount, now, managedPayment))
	transition("managed_refund",
		func() { checkManaged("succeeded", 1250, 1, 1, 0, false) },
		func() { checkManaged("refunded", 0, 1, 1, 0, false) })
	keyOfReversal := "fulfillment:reverse:" + managedPurchase
	checkReversalCommit := func(wantCompleted int64) {
		t.Helper()
		var completed, remoteEffects int64
		if err := database.Table("external_fulfillment_jobs").Where("effect_key=? AND state='completed'", keyOfReversal).Count(&completed).Error; err != nil || completed != wantCompleted {
			t.Fatalf("reversal completion count = %d, want %d: %v", completed, wantCompleted, err)
		}
		if err := destinationDB.Table("fulfillment_destination_inbox").Where("effect_key=? AND operation='reverse'", keyOfReversal).Count(&remoteEffects).Error; err != nil || remoteEffects != 1 {
			t.Fatalf("independent reversal effect count = %d, want 1: %v", remoteEffects, err)
		}
	}
	interruptedReversal := processExternal("before_external_fulfillment_commit")
	checkReversalCommit(0)
	killAtBarrier(t, interruptedReversal, "external_reverse_before_worker_commit")
	killAtBarrier(t, fulfillment, "external_destination_after_reversal_commit")
	fulfillment, fulfillmentURL = startFulfillment()
	checkReversalCommit(0)
	reversal := processExternal("after_external_fulfillment_commit")
	killAtBarrier(t, reversal, "external_reverse_after_worker_commit")
	checkReversalCommit(1)
	checkExternal("reverse", true, false, true)
	late, err := effecthttp.NewFulfillmentClient(fulfillmentURL, token)
	if err != nil {
		t.Fatal(err)
	}
	if err := late.Apply(ctx, "fulfillment:grant:"+managedPurchase, managedPurchase, "grant"); err != nil {
		t.Fatal(err)
	}
	checkExternal("grant", true, false, true)
	checkManaged("refunded", 0, 1, 1, 0, false)
	reconcileEffect := startChildWithArgs(t, ctx, operatorBin, []string{"operator", "reconcile-external-fulfillment", "--effect", keyOfReversal},
		append(childEnv, "INTENTGUARD_REFERENCE_FULFILLMENT_URL="+fulfillmentURL, "INTENTGUARD_REFERENCE_FULFILLMENT_TOKEN="+token)...)
	if err := <-reconcileEffect.done; err != nil {
		t.Fatal("destination reconciliation CLI failed", err)
	}
	var matchedExternal int64
	if err := database.Table("external_fulfillment_observations").Where("effect_key=? AND status='matched' AND destination_reversed", keyOfReversal).Count(&matchedExternal).Error; err != nil || matchedExternal != 2 {
		t.Fatalf("destination observation was not durably reconciled: %d %v", matchedExternal, err)
	}

	t.Log("independent destination schema preserved grant and reversal across process loss")

	closedDisputeStamp := time.Now().Unix() + 1
	body = []byte(fmt.Sprintf(`{"object":"event","id":"evt_managed_dispute_won","account":"%s","type":"charge.dispute.closed","livemode":false,"created":%d,"data":{"object":{"id":"dp_managed_fixture","object":"dispute","status":"won","charge":"ch_managed_fixture","payment_intent":"%s","amount":1250,"currency":"usd"}}}`, managedAccount, closedDisputeStamp, managedPayment))
	deliver(false)
	closeWorker := startChild(t, ctx, workerBin, append(managedEnv, "INTENTGUARD_TEST_BARRIER=after_commit")...)
	expectLine(t, ctx, closeWorker, "barrier:after_commit")
	killAtBarrier(t, closeWorker, "after_dispute_close_before_settlement")
	checkManaged("refunded", 0, 1, 1, 0, true)

	providerMu.Lock()
	providerRefunded = 2500
	providerMu.Unlock()
	for _, expected := range []struct{ balance, quiescence string }{{"pending", "pending"}, {"available", "verified"}} {
		providerMu.Lock()
		providerBalanceStatus = expected.balance
		providerMu.Unlock()
		reconcile := startChildWithArgs(t, ctx, operatorBin, []string{"sandbox-payment", "reconcile", "--purchase", managedPurchase}, sandboxEnv...)
		if err := <-reconcile.done; err != nil {
			t.Fatal("independent reconciliation process failed", err)
		}
		var matching int64
		if err := database.Table("provider_ledger_observations").Where(`purchase_id=? AND status='matched' AND local_net_minor=0 AND provider_net_minor=0
			AND quiescence_status=? AND settlement_evidence->'Capture'->>'Status'=?`, managedPurchase, expected.quiescence, expected.balance).Count(&matching).Error; err != nil || matching != 1 {
			t.Fatalf("independent provider observation for %s: %d %v", expected.balance, matching, err)
		}
		t.Logf("provider %s yielded quiescence %s, despite availability date in the past", expected.balance, expected.quiescence)
	}
	t.Log("independent provider fixture and PostgreSQL ledger matched after worker restarts")
	t.Run("automatic_debit_provisional_failure", func(t *testing.T) {
		testAutomaticDebitFailure(t, ctx, database, operatorBin, workerBin, compensationBin, secret, childEnv, "usd", "us_bank_account", "pm_usBankAccount_insufficientFunds")
	})
	t.Run("sepa_debit_provisional_failure", func(t *testing.T) {
		testAutomaticDebitFailure(t, ctx, database, operatorBin, workerBin, compensationBin, secret, childEnv, "eur", "sepa_debit", "pm_sepaDebit_failedDelayed_de")
	})
	t.Run("failed_refund_requires_settled_balance_pair", func(t *testing.T) {
		defer func() {
			providerMu.Lock()
			failedRefundMode = ""
			providerMu.Unlock()
		}()
		for _, want := range []struct{ mode, quiescence string }{{"unpaired", "pending"}, {"pending", "pending"}, {"available", "verified"}} {
			providerMu.Lock()
			failedRefundMode = want.mode
			providerMu.Unlock()
			process := startChildWithArgs(t, ctx, operatorBin, []string{"sandbox-payment", "reconcile", "--purchase", managedPurchase}, sandboxEnv...)
			if err := <-process.done; err != nil {
				t.Fatal(err)
			}
			var got string
			if err := database.Raw(`SELECT quiescence_status FROM provider_ledger_observations WHERE purchase_id=?
				ORDER BY observed_at DESC,id DESC LIMIT 1`, managedPurchase).Scan(&got).Error; err != nil || got != want.quiescence {
				t.Fatalf("failed refund mode %s yielded %s, want %s: %v", want.mode, got, want.quiescence, err)
			}
			t.Logf("failed refund balance mode=%s quiescence=%s", want.mode, got)
		}
	})
	t.Run("ledger_monitor_detects_offsetting_postings_after_local_drain", func(t *testing.T) {
		check := func(conn *db.DB, severity string) {
			t.Helper()
			events, err := conn.LedgerConsistencyTrace(ctx, managedPurchase)
			if err != nil {
				t.Fatal(err)
			}
			if err := trace.VerifyChain(events); err != nil {
				t.Fatal(err)
			}
			findings := invariants.NewLCY17().Check(events, invariants.CheckContext{})
			if len(findings) != 1 || findings[0].Severity != severity {
				t.Fatalf("ledger evidence: expected %s, got %+v", severity, findings)
			}
		}
		check(database, "indeterminate")
		tx := database.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		defer tx.Rollback()
		if err := tx.Exec(`INSERT INTO ledger_entries(id,purchase_id,source,source_ref,entry_type,amount_minor,currency,effective_at)
			VALUES (?,?,'stripe','pi_extra_lcy17','capture',700,'usd',clock_timestamp()),
			       (?,?,'stripe','re_extra_lcy17','refund',-700,'usd',clock_timestamp())`,
			uuid.NewString(), managedPurchase, uuid.NewString(), managedPurchase).Error; err != nil {
			t.Fatal(err)
		}
		check(&db.DB{DB: tx}, "error")
	})
	t.Run("full_refund_monitor_detects_missing_local_reversal", func(t *testing.T) {
		events, err := database.LedgerConsistencyTrace(ctx, managedPurchase)
		if err != nil {
			t.Fatal(err)
		}
		if findings := invariants.NewLCY10().Check(events, invariants.CheckContext{}); len(findings) != 0 {
			t.Fatalf("full refund and local reversal should agree: %+v", findings)
		}
		tx := database.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		defer tx.Rollback()
		if err := tx.Exec("UPDATE local_entitlements SET reversed_at=NULL,reversed_quantity=0 WHERE purchase_id=?", managedPurchase).Error; err != nil {
			t.Fatal(err)
		}
		events, err = (&db.DB{DB: tx}).LedgerConsistencyTrace(ctx, managedPurchase)
		if err != nil {
			t.Fatal(err)
		}
		findings := invariants.NewLCY10().Check(events, invariants.CheckContext{})
		if len(findings) != 1 || findings[0].Severity != "error" || findings[0].Explanation != "full refund left inventory and entitlements unreversed" {
			t.Fatalf("full refund without local reversal was not flagged: %+v", findings)
		}
	})
	// Refunds do not restore the gross reusable grant budget.
	checkBudget(0, 1250)

	t.Run("revocation_after_interrupted_confirmation", func(t *testing.T) {
		const item, payment = "revocation-item", "pi_revocation_fixture"
		intent, purchase := uuid.NewString(), uuid.NewString()
		if err := database.SetInitialInventory(ctx, managedMerchant, item, 1); err != nil {
			t.Fatal(err)
		}
		for _, row := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
				VALUES (?,'fixture',?,'usd',1500,?,'APPROVED',clock_timestamp()+interval '1 hour')`, []any{intent, managedMerchant, []byte("revocation")}},
			{"INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'revocation-fixture','pending')", []any{purchase, intent}},
			{"INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,?,1)", []any{intent, item}},
		} {
			if err := database.Exec(row.query, row.args...).Error; err != nil {
				t.Fatal(err)
			}
		}
		if _, err := database.ApproveQuote(ctx, db.QuoteApproval{PurchaseID: purchase, ItemID: item, Quantity: 1,
			UnitPriceMinor: 1500, RequestKey: intent, ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
			t.Fatal(err)
		}
		var confirmPosts atomic.Int32
		sandbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/account":
				json.NewEncoder(w).Encode(map[string]string{"id": managedAccount, "object": "account"})
			case (r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents") ||
				(r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents/"+payment):
				json.NewEncoder(w).Encode(map[string]any{"id": payment, "livemode": false, "status": "requires_payment_method",
					"capture_method": "manual", "amount": 1500, "amount_received": 0, "currency": "usd", "created": now,
					"metadata": map[string]string{"intentguard_request": fmt.Sprintf("%x", sha256.Sum256([]byte(intent)))}})
			case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents/"+payment+"/confirm":
				confirmPosts.Add(1)
				w.WriteHeader(http.StatusConflict)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer sandbox.Close()
		env := append(append([]string(nil), childEnv...), "INTENTGUARD_TEST_STRIPE_FIXTURE_URL="+sandbox.URL,
			"STRIPE_TEST_SECRET_KEY=sk_test_revocation_fixture")
		checkout := startChildWithArgs(t, ctx, operatorBin, []string{"sandbox-checkout", "--purchase", purchase}, env...)
		if err := <-checkout.done; err != nil {
			t.Fatalf("revocation fixture checkout: %v", err)
		}
		confirm := []string{"sandbox-payment", "confirm", "--purchase", purchase}
		paused := startChildWithArgs(t, ctx, operatorBin, confirm, append(env, "INTENTGUARD_TEST_STRIPE_BEFORE_POST=1")...)
		expectLine(t, ctx, paused, "barrier:before_stripe_post")
		killAtBarrier(t, paused, "before_revoked_confirmation_transport")
		if err := database.WithContext(ctx).Exec("UPDATE intents SET status='REVOKED' WHERE id=?", intent).Error; err != nil {
			t.Fatal(err)
		}
		restarted := startChildWithArgs(t, ctx, operatorBin, confirm, env...)
		expectLine(t, ctx, restarted, "approval has been revoked")
		if err := <-restarted.done; err == nil || confirmPosts.Load() != 0 {
			t.Fatalf("confirmation after revocation: posts=%d err=%v", confirmPosts.Load(), err)
		}
		var journal struct{ Revocations, Gates, Writes int64 }
		if err := database.Raw(`SELECT
			(SELECT count(*) FROM managed_revocation_evidence WHERE intent_id=?) AS revocations,
			count(*) FILTER (WHERE phase='transport_gate') AS gates,
			count(*) FILTER (WHERE phase='request_written' OR phase='provider_confirmed') AS writes
			FROM payment_dispatch_expiry_journal WHERE purchase_id=? AND operation='confirm'`, intent, purchase).Scan(&journal).Error; err != nil ||
			journal.Revocations != 1 || journal.Gates != 1 || journal.Writes != 0 {
			t.Fatalf("restart revocation evidence: %+v %v", journal, err)
		}
		t.Logf("durable revocations=%d pre-crash gates=%d confirmation POSTs=%d", journal.Revocations, journal.Gates, confirmPosts.Load())
	})
	t.Run("failed_refund_restores_external_entitlement", func(t *testing.T) {
		stamp := time.Now().Unix() + 1
		// Model a destination reversal whose coordinator acknowledgment was lost.
		// Leave the independently stored destination state intact.
		reverseKey := "fulfillment:reverse:" + managedPurchase
		reset := database.Exec(`UPDATE external_fulfillment_jobs SET state='queued',destination_verified_at=NULL,
			next_attempt_at=clock_timestamp(), recovery_deadline_at=clock_timestamp()+interval '2 minutes'
			WHERE effect_key=? AND state='completed'`, reverseKey)
		if reset.Error != nil || reset.RowsAffected != 1 {
			t.Fatalf("prepare pending reversal evidence: rows=%d err=%v", reset.RowsAffected, reset.Error)
		}
		providerMu.Lock()
		refundLateFailure = true
		providerMu.Unlock()
		body = []byte(fmt.Sprintf(`{"object":"event","id":"evt_managed_late_refund_failure","account":"%s","type":"refund.failed","livemode":false,"created":%d,"data":{"object":{"id":"re_managed_fixture","object":"refund","status":"failed","charge":"ch_managed_fixture","payment_intent":"%s","amount":1250,"currency":"usd"}}}`, managedAccount, stamp, managedPayment))
		deliver(false)
		worker := startChild(t, ctx, workerBin, append(managedEnv, "INTENTGUARD_TEST_BARRIER=after_commit")...)
		expectLine(t, ctx, worker, "barrier:after_commit")
		killAtBarrier(t, worker, "refund_failure_waits_for_reversal_readback")
		var deferred bool
		if err := database.Raw(`SELECT i.processing_state='queued' AND i.classification_retry_at>clock_timestamp()
			AND NOT EXISTS(SELECT 1 FROM ledger_entries WHERE purchase_id=? AND entry_type='refund_failure')
			FROM inbox i JOIN provider_events e ON e.id=i.provider_event_id
			WHERE e.provider_event_id='evt_managed_late_refund_failure'`, managedPurchase).Scan(&deferred).Error; err != nil || !deferred {
			t.Fatalf("refund correction did not defer while reversal was unresolved: %t %v", deferred, err)
		}
		reconciled := processExternal("after_external_fulfillment_commit")
		killAtBarrier(t, reconciled, "after_reversal_readback_commit")
		if err := database.Exec(`UPDATE inbox SET classification_retry_at=clock_timestamp()
			WHERE provider_event_id=(SELECT id FROM provider_events WHERE provider_event_id='evt_managed_late_refund_failure')`).Error; err != nil {
			t.Fatal(err)
		}
		worker = startChild(t, ctx, workerBin, append(managedEnv, "INTENTGUARD_TEST_BARRIER=before_commit")...)
		expectLine(t, ctx, worker, "barrier:before_commit")
		killAtBarrier(t, worker, "before_refund_failure_correction_commit")
		checkExternal("reverse", true, false, true)
		worker = startChild(t, ctx, workerBin, append(managedEnv, "INTENTGUARD_TEST_BARRIER=after_commit")...)
		expectLine(t, ctx, worker, "barrier:after_commit")
		killAtBarrier(t, worker, "after_refund_failure_correction_commit")
		grantKey := "fulfillment:grant:" + managedPurchase
		var attemptsBefore int64
		if err := database.Raw("SELECT attempts FROM external_fulfillment_jobs WHERE effect_key=?", grantKey).Scan(&attemptsBefore).Error; err != nil {
			t.Fatal(err)
		}
		historical := database.Exec(`UPDATE external_fulfillment_jobs SET state='failed',recovery_reason='recovery_deadline_exceeded',
			created_at=clock_timestamp()-interval '6 minutes',recovery_deadline_at=clock_timestamp()-interval '1 minute',
			next_attempt_at=clock_timestamp()-interval '1 minute',destination_verified_at=NULL
			WHERE effect_key=? AND destination_verified_at IS NOT NULL`, grantKey)
		if historical.Error != nil || historical.RowsAffected != 1 {
			t.Fatalf("prepare verified historical grant: rows=%d error=%v", historical.RowsAffected, historical.Error)
		}
		observedGrant := processExternal("after_external_fulfillment_commit")
		killAtBarrier(t, observedGrant, "historical_grant_readback_before_restoration")
		var historicalVerified bool
		if err := database.Raw(`SELECT state='completed' AND attempts=? FROM external_fulfillment_jobs WHERE effect_key=?`,
			attemptsBefore, grantKey).Scan(&historicalVerified).Error; err != nil || !historicalVerified {
			t.Fatalf("historical grant recovery required a repeat or lost verification: %t %v", historicalVerified, err)
		}
		interrupted := processExternal("before_external_fulfillment_commit")
		checkExternal("restore", true, true, false)
		killAtBarrier(t, interrupted, "after_restoration_destination_commit")
		killAtBarrier(t, fulfillment, "restart_after_destination_restoration")
		fulfillment, fulfillmentURL = startFulfillment()
		restarted := processExternal("after_external_fulfillment_commit")
		killAtBarrier(t, restarted, "after_external_restoration_coordinator_commit")
		deliver(false)
		checkExternal("restore", true, true, false)
		var got struct{ Restorations, DestinationGrants, Credit, Units, Duplicate int64 }
		if err := database.Raw(`SELECT
			(SELECT count(*) FROM external_fulfillment_jobs WHERE purchase_id=? AND operation='restore' AND state='completed' AND destination_verified_at IS NOT NULL) AS restorations,
			(SELECT count(*) FROM ledger_entries WHERE purchase_id=? AND entry_type='refund_failure' AND amount_minor=1250) AS credit,
			(SELECT count(*) FROM active_local_entitlements WHERE purchase_id=?) AS units,
			(SELECT duplicate_deliveries FROM provider_events WHERE provider_event_id='evt_managed_late_refund_failure') AS duplicate`, managedPurchase, managedPurchase, managedPurchase).Scan(&got).Error; err != nil || got.Restorations != 1 || got.Credit != 1 || got.Units != 1 || got.Duplicate != 1 {
			t.Fatalf("external refund correction: %+v %v", got, err)
		}
		if err := destinationDB.Table("fulfillment_destination_inbox").Where("purchase_id=? AND operation='grant'", managedPurchase).Count(&got.DestinationGrants).Error; err != nil || got.DestinationGrants != 1 {
			t.Fatalf("restoration issued a second grant: %+v %v", got, err)
		}
		body = []byte(fmt.Sprintf(`{"object":"event","id":"evt_managed_loss_after_restoration","account":"%s","type":"charge.dispute.closed","livemode":false,"created":%d,"data":{"object":{"id":"du_after_restoration","object":"dispute","status":"lost","charge":"ch_managed_fixture","payment_intent":"%s","amount":1250,"currency":"usd"}}}`, managedAccount, stamp+1, managedPayment))
		deliver(false)
		worker = startChild(t, ctx, workerBin, append(managedEnv, "INTENTGUARD_TEST_BARRIER=after_commit")...)
		expectLine(t, ctx, worker, "barrier:after_commit")
		killAtBarrier(t, worker, "new_verified_loss_after_restoration")
		revoked := processExternal("after_external_fulfillment_commit")
		killAtBarrier(t, revoked, "new_reversal_after_restoration")
		checkExternal("revoke_restored", true, false, true)
		remote, err := effecthttp.NewFulfillmentClient(fulfillmentURL, token)
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Apply(ctx, "fulfillment:restore:"+managedPurchase, managedPurchase, "restore"); err != nil {
			t.Fatal(err)
		}
		checkExternal("revoke_restored", true, false, true)
	})
}
