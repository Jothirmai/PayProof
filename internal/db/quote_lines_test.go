package db

import (
	"slices"
	"testing"
)

func TestCanonicalPayableCartZeroTolerance(t *testing.T) {
	input := QuoteApproval{Lines: []QuoteLine{{"z", 1, 500}, {"a", 1, 700}}, PayableComponents: PayableComponents{100, 120, 80}}
	lines, total, quantity, err := canonicalQuoteLines(input)
	if err != nil || total != 1500 || quantity != 2 || lines[0].ItemID != "a" {
		t.Fatalf("unexpected canonical cart: %v %d %d %v", lines, total, quantity, err)
	}
	slices.Reverse(input.Lines)
	reordered, otherTotal, _, err := canonicalQuoteLines(input)
	if err != nil || otherTotal != total || !slices.Equal(lines, reordered) {
		t.Fatal("input order changed canonical cart")
	}
	for _, amount := range []int64{1499, 1501} {
		if _, err := allocateApprovedCapture(lines, amount, total, 300); err == nil {
			t.Fatalf("accepted undeclared rounding tolerance: %d", amount)
		}
	}
}
