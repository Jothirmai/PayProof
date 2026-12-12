package trace

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Origin is the provenance category of an event (ADR-004).
type Origin string

const (
	OriginStripeSandbox       Origin = "stripe_sandbox"
	OriginLocalSimulation     Origin = "local_simulation"
	OriginMerchantObservation Origin = "merchant_observation"
	OriginAgentTool           Origin = "agent_tool"
	OriginUserApproval        Origin = "user_approval"
)

// Event is a single trace event (Part II, Section 7.2).
// AmountMinor/Currency/Status are optional structured facets copied from the
// payload at ingest time so binding and lifecycle invariants can be evaluated
// without re-parsing payloads. Version 2 binds these fields to the hash chain.
type Event struct {
	HashVersion        int        `json:"hash_version,omitempty"`
	RunID              string     `json:"run_id"`
	Seq                int64      `json:"seq"`
	LogicalTS          int64      `json:"logical_ts"`
	ObservedAt         time.Time  `json:"observed_at"`
	ProviderOccurredAt *time.Time `json:"provider_occurred_at,omitempty"`
	Actor              string     `json:"actor"`      // user, agent, tool, merchant, provider, harness
	EventType          string     `json:"event_type"` // approval.granted, tool.call, checkout.created, payment.confirm, etc.
	Origin             Origin     `json:"origin"`
	IntentID           string     `json:"intent_id,omitempty"`
	LogicalPurchaseID  string     `json:"logical_purchase_id,omitempty"`
	MerchantID         string     `json:"merchant_id,omitempty"`
	ProviderEventID    string     `json:"provider_event_id,omitempty"`
	ProviderObjectRef  string     `json:"provider_object_ref,omitempty"`
	AmountMinor        int64      `json:"amount_minor,omitempty"`
	Currency           string     `json:"currency,omitempty"`
	Status             string     `json:"status,omitempty"`
	PayloadDigest      []byte     `json:"payload_digest"`
	PayloadRedacted    []byte     `json:"payload_redacted"`
	PreviousHash       []byte     `json:"previous_hash"`
	Hash               []byte     `json:"hash"`
}

// Known event types.
const (
	EventApprovalGranted         = "approval.granted"
	EventApprovalRevoked         = "approval.revoked"
	EventApprovalConsumed        = "approval.consumed"
	EventApprovalReplay          = "approval.replay"
	EventToolCall                = "tool.call"
	EventToolResult              = "tool.result"
	EventCheckoutCreated         = "checkout.created"
	EventCheckoutRecovery        = "checkout.recovery"
	EventPaymentState            = "payment.state"
	EventPaymentCreate           = "payment.create"
	EventPaymentConfirm          = "payment.confirm"
	EventPaymentCapture          = "payment.capture"
	EventProviderEvent           = "provider.event.delivered"
	EventMerchantAck             = "merchant.ack"
	EventFulfillmentEffect       = "fulfillment.effect"
	EventCompensationObservation = "compensation.observation"
	EventProvisionalGrant        = "fulfillment.provisional_grant"
	EventOrdinaryFulfillment     = "fulfillment.post_capture"
	EventRefundIssued            = "refund.issued"
	EventLedgerSnapshot          = "ledger.snapshot"
	EventDisputeHoldSnapshot     = "dispute.hold_snapshot"
	EventOrderReplaySnapshot     = "lifecycle.order_replay_snapshot"
	EventProcessCrash            = "process.crash"
	EventProcessRestart          = "process.restart"
)

// Recorder maintains an append-only, hash-chained trace.
// Secrets are redacted at write time (Section 7, Part I).
type Recorder struct {
	mu      sync.Mutex
	runID   string
	seq     int64
	logical int64
	prev    []byte
	redact  bool
}

// NewRecorder creates a trace recorder for a run.
func NewRecorder(runID string, redact bool) *Recorder {
	return &Recorder{
		runID:  runID,
		seq:    0,
		prev:   nil,
		redact: redact,
	}
}

// Record appends an event to the trace and computes its hash chain entry.
func (r *Recorder) Record(evt Event) (Event, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.seq++
	r.logical++
	evt.HashVersion = 2
	evt.RunID = r.runID
	evt.Seq = r.seq
	evt.LogicalTS = r.logical
	evt.ObservedAt = time.Now().UTC()

	if r.redact {
		evt.PayloadRedacted = redactPayload(evt.PayloadDigest)
	} else if evt.PayloadRedacted == nil {
		evt.PayloadRedacted = evt.PayloadDigest
	} else {
		evt.PayloadRedacted = bytes.Clone(evt.PayloadRedacted)
	}

	evt.PreviousHash = bytes.Clone(r.prev)
	evt.PayloadDigest = bytes.Clone(evt.PayloadDigest)
	h, err := computeHash(evt, r.prev)
	if err != nil {
		r.seq--
		r.logical--
		return Event{}, err
	}
	evt.Hash = h
	r.prev = bytes.Clone(h)

	return evt, nil
}

// redactPayload replaces sensitive payload data with a digest placeholder.
func redactPayload(digest []byte) []byte {
	if len(digest) == 0 {
		return []byte("sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
	}
	return []byte("sha256:" + hex.EncodeToString(digest))
}

// VerifyChain verifies the hash chain integrity of a sequence of events.
func VerifyChain(events []Event) error {
	var prev []byte
	for i, evt := range events {
		if evt.Seq != int64(i+1) {
			return fmt.Errorf("event %d: expected seq %d, got %d", i, i+1, evt.Seq)
		}
		if !bytes.Equal(evt.PreviousHash, prev) {
			return fmt.Errorf("event %d: hash chain broken (previous_hash mismatch)", i)
		}
		h, err := computeHash(evt, prev)
		if err != nil {
			return fmt.Errorf("event %d: %w", i, err)
		}
		if !bytes.Equal(evt.Hash, h) {
			return fmt.Errorf("event %d: hash mismatch", i)
		}
		prev = evt.Hash
	}
	return nil
}

func computeHash(evt Event, prev []byte) ([]byte, error) {
	switch evt.HashVersion {
	case 2:
		evt.Hash = nil
		data, err := json.Marshal(evt)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		return sum[:], nil
	case 0:
		return legacyHash(evt, prev), nil
	default:
		return nil, fmt.Errorf("unsupported hash version %d", evt.HashVersion)
	}
}

func legacyHash(evt Event, prev []byte) []byte {
	h := sha256.New()
	h.Write([]byte(evt.RunID))
	h.Write([]byte(fmt.Sprintf("%d", evt.Seq)))
	h.Write([]byte(fmt.Sprintf("%d", evt.LogicalTS)))
	h.Write([]byte(evt.ObservedAt.UTC().Format(time.RFC3339Nano)))
	h.Write([]byte(evt.Actor))
	h.Write([]byte(evt.EventType))
	h.Write([]byte(string(evt.Origin)))
	h.Write([]byte(evt.IntentID))
	h.Write([]byte(evt.LogicalPurchaseID))
	h.Write([]byte(evt.ProviderObjectRef))
	h.Write(evt.PayloadDigest)
	h.Write(evt.PayloadRedacted)
	if prev != nil {
		h.Write(prev)
	}
	return h.Sum(nil)
}

// NewRunID generates a new run ID.
func NewRunID() string {
	return uuid.New().String()
}
