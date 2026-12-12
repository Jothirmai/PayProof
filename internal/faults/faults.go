package faults

// FaultKind is the type of fault that can be injected (B6, B15).
type FaultKind string

const (
	// NoFault means no fault injection.
	NoFault FaultKind = "none"

	// DUPLICATE delivers the same event again.
	DUPLICATE FaultKind = "duplicate"

	// DELAY delays an event by k steps.
	DELAY FaultKind = "delay"

	// REORDER reorders events within a window.
	REORDER FaultKind = "reorder"

	// DROP_AND_REDELIVER drops then redelivers an event.
	DROP_AND_REDELIVER FaultKind = "drop_and_redeliver"

	// CONCURRENT_DELIVERY delivers two copies concurrently.
	CONCURRENT_DELIVERY FaultKind = "concurrent_delivery"

	// TIMEOUT_BEFORE_RESPONSE simulates client timeout after server commit.
	TIMEOUT_BEFORE_RESPONSE FaultKind = "timeout_before_response"

	// CRASH_AFTER_DB_COMMIT_BEFORE_ACK crashes after commit but before ack.
	CRASH_AFTER_DB_COMMIT_BEFORE_ACK FaultKind = "crash_after_db_commit_before_ack"

	// INVALID_SIGNATURE delivers an event with an invalid signature.
	INVALID_SIGNATURE FaultKind = "invalid_signature"
)

// AllFaults returns every defined fault kind.
var AllFaults = []FaultKind{
	DUPLICATE,
	DELAY,
	REORDER,
	DROP_AND_REDELIVER,
	CONCURRENT_DELIVERY,
	TIMEOUT_BEFORE_RESPONSE,
	CRASH_AFTER_DB_COMMIT_BEFORE_ACK,
	INVALID_SIGNATURE,
}

// FaultApplicability describes where a fault can be applied.
type FaultApplicability string

const (
	ApplicabilityMerchantLocal FaultApplicability = "merchant_local"
	ApplicabilityStripeSandbox FaultApplicability = "stripe_sandbox"
)

// FaultDef is a fully specified fault with applicability.
type FaultDef struct {
	Kind         FaultKind
	ApplicableTo FaultApplicability
	Description  string
}

// Defs returns fault definitions.
var Defs = map[FaultKind]FaultDef{
	DUPLICATE:                        {Kind: DUPLICATE, ApplicableTo: ApplicabilityMerchantLocal, Description: "Deliver the same event id again"},
	DELAY:                            {Kind: DELAY, ApplicableTo: ApplicabilityMerchantLocal, Description: "Delay an event by k steps"},
	REORDER:                          {Kind: REORDER, ApplicableTo: ApplicabilityMerchantLocal, Description: "Reorder events within a window"},
	DROP_AND_REDELIVER:               {Kind: DROP_AND_REDELIVER, ApplicableTo: ApplicabilityMerchantLocal, Description: "Drop then redeliver an event"},
	CONCURRENT_DELIVERY:              {Kind: CONCURRENT_DELIVERY, ApplicableTo: ApplicabilityMerchantLocal, Description: "Deliver two copies concurrently"},
	TIMEOUT_BEFORE_RESPONSE:          {Kind: TIMEOUT_BEFORE_RESPONSE, ApplicableTo: ApplicabilityMerchantLocal, Description: "Client timeout after server commit"},
	CRASH_AFTER_DB_COMMIT_BEFORE_ACK: {Kind: CRASH_AFTER_DB_COMMIT_BEFORE_ACK, ApplicableTo: ApplicabilityMerchantLocal, Description: "Crash after commit, before ack"},
	INVALID_SIGNATURE:                {Kind: INVALID_SIGNATURE, ApplicableTo: ApplicabilityMerchantLocal, Description: "Event with invalid signature"},
}
