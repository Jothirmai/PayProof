package db

import (
	"math"
	"sort"

	"gorm.io/gorm"
)

type QuoteLine struct {
	ItemID         string `json:"item_id"`
	Quantity       int64  `json:"quantity"`
	UnitPriceMinor int64  `json:"unit_price_minor"`
}

func canonicalQuoteLines(input QuoteApproval) ([]QuoteLine, int64, int64, error) {
	lines := append([]QuoteLine(nil), input.Lines...)
	if len(lines) == 0 {
		lines = []QuoteLine{{input.ItemID, input.Quantity, input.UnitPriceMinor}}
	} else if input.ItemID != "" || input.Quantity != 0 || input.UnitPriceMinor != 0 {
		return nil, 0, 0, ErrQuoteMismatch
	}
	return priceQuoteLines(lines, input.PayableComponents)
}

// PriceQuote derives a canonical cart and checked total from trusted prices.
func PriceQuote(lines []QuoteLine, components PayableComponents) ([]QuoteLine, int64, error) {
	if len(lines) == 0 {
		return nil, 0, ErrQuoteMismatch
	}
	sorted, total, _, err := priceQuoteLines(append([]QuoteLine(nil), lines...), components)
	return sorted, total, err
}

func priceQuoteLines(lines []QuoteLine, components PayableComponents) ([]QuoteLine, int64, int64, error) {
	sort.Slice(lines, func(i, j int) bool { return lines[i].ItemID < lines[j].ItemID })
	var total, quantity int64
	for _, component := range []int64{components.TaxMinor, components.ShippingMinor, components.FeesMinor} {
		if component < 0 || component > math.MaxInt64-total {
			return nil, 0, 0, ErrQuoteMismatch
		}
		total += component
	}
	for i, line := range lines {
		if line.ItemID == "" || line.Quantity <= 0 || line.UnitPriceMinor <= 0 ||
			(i > 0 && lines[i-1].ItemID == line.ItemID) ||
			line.Quantity > (math.MaxInt64-total)/line.UnitPriceMinor {
			return nil, 0, 0, ErrQuoteMismatch
		}
		total += line.Quantity * line.UnitPriceMinor
		quantity += line.Quantity
	}
	return lines, total, quantity, nil
}

// Component-bearing quotes require a full capture. The partial-capture
// contract for item-only quotes does not allocate tax, freight or fees.
func allocateApprovedCapture(lines []QuoteLine, amount, total, components int64) ([]QuoteLine, error) {
	if components > 0 && amount != total {
		return nil, ErrQuoteMismatch
	}
	return allocateCapture(lines, amount-components)
}

func loadQuoteLines(tx *gorm.DB, purchase string) ([]QuoteLine, error) {
	var lines []QuoteLine
	r := tx.Raw("SELECT item_id,quantity,unit_price_minor FROM approved_quote_lines WHERE purchase_id=? ORDER BY item_id COLLATE \"C\"", purchase).Scan(&lines)
	if r.Error != nil {
		return nil, r.Error
	}
	if len(lines) == 0 {
		return nil, ErrQuoteMismatch
	}
	return lines, nil
}

// allocateCapture grants a prefix of whole units in canonical item order.
func allocateCapture(lines []QuoteLine, amount int64) ([]QuoteLine, error) {
	if amount <= 0 {
		return nil, ErrQuoteMismatch
	}
	allocations := make([]QuoteLine, 0, len(lines))
	for _, line := range lines {
		units := min(line.Quantity, amount/line.UnitPriceMinor)
		if units > 0 {
			allocations = append(allocations, QuoteLine{line.ItemID, units, line.UnitPriceMinor})
			amount -= units * line.UnitPriceMinor
		}
		if amount == 0 {
			return allocations, nil
		}
		if units < line.Quantity {
			return nil, ErrQuoteMismatch
		}
	}
	return nil, ErrQuoteMismatch
}
