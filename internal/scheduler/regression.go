package scheduler

import (
	"encoding/json"
	"fmt"
	"go/format"
)

// FulfillmentRegression generates the fixed-model Go regression for a witness.
func FulfillmentRegression(steps []Step, mutant FulfillmentModel) ([]byte, error) {
	raw, err := json.Marshal(steps)
	if err != nil {
		return nil, err
	}
	return format.Source([]byte(fmt.Sprintf(`package regression
import (
    "encoding/json"
    "os"
    "testing"
    "intentguard.ai/internal/scheduler"
)
func TestFulfillmentCounterexample(t *testing.T) {
    var steps []scheduler.Step
    if err := json.Unmarshal([]byte(%q), &steps); err != nil { t.Fatal(err) }
    model := scheduler.FulfillmentModel{}
    if os.Getenv("PAYPROOF_REGRESSION_MUTANT") == "1" {
        model = scheduler.FulfillmentModel{LoseReceipt: %t, UnsafeReadThenWrite: %t}
    }
    _, violation, err := model.Replay(steps)
    if err != nil { t.Fatal(err) }
    if violation != nil { t.Fatalf("fulfillment invariant failed: %%+v", violation) }
}
`, string(raw), mutant.LoseReceipt, mutant.UnsafeReadThenWrite)))
}
