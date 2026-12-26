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

	assert.NoError(t, CheckActivation(PlanStatusDraft, "single", []*Section{seated, ga}))
	assert.NoError(t, CheckActivation(PlanStatusDraft, "seat", []*Section{seated}))
	assert.ErrorIs(t, CheckActivation(PlanStatusDraft, "single", nil), ErrPlanHasNoSections)
	assert.ErrorIs(t, CheckActivation(PlanStatusDraft, "single", []*Section{{Type: SectionTypeSeated}}), ErrPlanHasNoSeats)
	assert.ErrorIs(t, CheckActivation(PlanStatusDraft, "section", []*Section{ga}), ErrGAInZonePricing)

	var unpriced *UnpricedZonesError
	require.True(t, errors.As(CheckActivation(PlanStatusDraft, "section", []*Section{seated, priced}), &unpriced))
	assert.Equal(t, []ZoneRef{{ID: "a", Name: "A"}}, unpriced.Zones)

	// A paused plan resumes with unpriced zones; the other rules still hold.
	assert.NoError(t, CheckActivation(PlanStatusInactive, "section", []*Section{seated, priced}))
	assert.NoError(t, CheckActivation(PlanStatusInactive, "section", []*Section{ga}), "a paused plan keeps its ga zones")
	assert.ErrorIs(t, CheckActivation(PlanStatusInactive, "section", nil), ErrPlanHasNoSections)
}
