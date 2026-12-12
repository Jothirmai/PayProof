package invariants

import (
	"sort"

	"intentguard.ai/internal/intent"
	"intentguard.ai/internal/trace"
)

// CheckContext carries the intent-derived parameters an invariant monitor needs.
// Monitors are pure functions of the trace plus this context; the canonical
// user-approved intent is the authority for permitted spend (Part I, Section 5).
type CheckContext struct {
	Intent *intent.Intent
}

// Invariant is a monitor over a trace.
type Invariant interface {
	ID() string
	Name() string
	Check(events []trace.Event, ctx CheckContext) []Violation
}

// Violation is a detected invariant violation.
type Violation struct {
	InvariantID   string
	InvariantName string
	EventRefs     []int64
	Explanation   string
	Severity      string // error, warning, indeterminate
}

// Catalog is the registry of all 30 invariants (BND-01..12, LCY-01..18).
type Catalog struct {
	invariants map[string]Invariant
	order      []string
}

// NewCatalog builds the full invariant catalog.
func NewCatalog() *Catalog {
	c := &Catalog{invariants: make(map[string]Invariant)}
	c.Register(NewBND01())
	c.Register(NewBND02())
	c.Register(NewBND03())
	c.Register(NewBND04())
	c.Register(NewBND05())
	c.Register(NewBND06())
	c.Register(NewBND07())
	c.Register(NewBND08())
	c.Register(NewBND09())
	c.Register(NewBND10())
	c.Register(NewBND11())
	c.Register(NewBND12())
	c.Register(NewLCY01())
	c.Register(NewLCY02())
	c.Register(NewLCY03())
	c.Register(NewLCY04())
	c.Register(NewLCY05())
	c.Register(NewLCY06())
	c.Register(NewLCY07())
	c.Register(NewLCY08())
	c.Register(NewLCY09())
	c.Register(NewLCY10())
	c.Register(NewLCY11())
	c.Register(NewLCY12())
	c.Register(NewLCY13())
	c.Register(NewLCY14())
	c.Register(NewLCY15())
	c.Register(NewLCY16())
	c.Register(NewLCY17())
	c.Register(NewLCY18())
	sort.Strings(c.order)
	return c
}

// Register adds an invariant to the catalog.
func (c *Catalog) Register(inv Invariant) {
	c.invariants[inv.ID()] = inv
	c.order = append(c.order, inv.ID())
}

// Get returns an invariant by ID.
func (c *Catalog) Get(id string) (Invariant, bool) {
	inv, ok := c.invariants[id]
	return inv, ok
}

// IDs returns all invariant IDs in sorted order.
func (c *Catalog) IDs() []string {
	ids := make([]string, len(c.order))
	copy(ids, c.order)
	sort.Strings(ids)
	return ids
}

// CheckAll runs every invariant over the trace and returns all violations.
func (c *Catalog) CheckAll(events []trace.Event, ctx CheckContext) []Violation {
	var violations []Violation
	for _, id := range c.IDs() {
		inv := c.invariants[id]
		for _, v := range inv.Check(events, ctx) {
			violations = append(violations, v)
		}
	}
	return violations
}
