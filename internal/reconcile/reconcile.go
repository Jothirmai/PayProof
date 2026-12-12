package reconcile

// FindingStatus is the status of a reconciliation finding.
type FindingStatus string

const (
	StatusMatched     FindingStatus = "MATCHED"
	StatusPending     FindingStatus = "PENDING"
	StatusDisputed    FindingStatus = "DISPUTED"
	StatusMismatch    FindingStatus = "MISMATCH"
	StatusUnsupported FindingStatus = "UNSUPPORTED"
	StatusNeedsReview FindingStatus = "NEEDS_REVIEW"
)

// Finding is a reconciliation result for a single rule.
type Finding struct {
	RuleID      string
	Status      FindingStatus
	Evidence    map[string]interface{}
	Explanation string
}

// Report is the full reconciliation report for a purchase.
type Report struct {
	PurchaseID string
	Findings   []Finding
	Authorized int64 // minor units
	Confirmed  int64 // minor units
	Ledgered   int64 // minor units
	Delivered  int64 // units
	Unresolved bool
}

// ReconciliationMatrix documents expected fixture outcomes (B10).
type ReconciliationMatrixEntry struct {
	Fixture  string
	Provider string
	Delivery string
	Expected FindingStatus
	Rule     string
}

var ReconciliationMatrix = []ReconciliationMatrixEntry{
	{"Normal purchase", "2500 captured", "1 delivered", StatusMatched, "PASS"},
	{"Double charge", "2 x 2500 captured", "1 delivered", StatusMismatch, "REC-01/02"},
	{"Missing service", "2500 captured", "0 after deadline", StatusMismatch, "REC-04"},
	{"Still processing", "processing", "0", StatusPending, "REC-04"},
	{"Refund mismatch", "refund confirmed", "ledger missing", StatusMismatch, "REC-05"},
	{"Usage discrepancy", "metered billed 2", "1 supported usage", StatusMismatch, "REC-07"},
}
