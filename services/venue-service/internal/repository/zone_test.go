package repository

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckActivation(t *testing.T) {
	seated := &Section{ID: "a", Name: "A", Type: SectionTypeSeated, RowCount: 1, ColumnCount: 2}
	priced := &Section{ID: "b", Name: "B", Type: SectionTypeSeated, RowCount: 1, ColumnCount: 1, PriceTierID: "tier"}
	ga := &Section{ID: "g", Name: "G", Type: SectionTypeGA, ColumnCount: 5}

	assert.NoError(t, CheckActivation("single", []*Section{seated, ga}))
	assert.NoError(t, CheckActivation("seat", []*Section{seated}))
	assert.ErrorIs(t, CheckActivation("single", nil), ErrPlanHasNoSections)
	assert.ErrorIs(t, CheckActivation("single", []*Section{{Type: SectionTypeSeated}}), ErrPlanHasNoSeats)
	assert.ErrorIs(t, CheckActivation("section", []*Section{ga}), ErrGAInZonePricing)

	var unpriced *UnpricedZonesError
	require.True(t, errors.As(CheckActivation("section", []*Section{seated, priced}), &unpriced))
	assert.Equal(t, []ZoneRef{{ID: "a", Name: "A"}}, unpriced.Zones)
}
