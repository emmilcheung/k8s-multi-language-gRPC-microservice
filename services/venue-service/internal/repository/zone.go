package repository

import (
	"context"
	"errors"
	"strings"
)

// A zone is a section of one seating plan, edited as a whole: its settings, its
// own price and its seats change together.

var (
	ErrReplacementUnsafe  = errors.New("only a paused plan without holds or order history can be replaced. Edit the current plan instead")
	ErrPlanReplaced       = errors.New("this plan has been replaced. Open its replacement to resume sales")
	ErrPlanNotDraft       = errors.New("existing zone prices cannot change after sales open; add a new zone")
	ErrModeLocked         = errors.New("ticket and pricing modes cannot change after sales open")
	ErrZonePositionLocked = errors.New("a zone with sold or reserved seats cannot be renamed or moved")
	ErrZoneNeedsPrice     = errors.New("new zones need a price on this plan")
	ErrSeatSelection      = errors.New("select seats from this zone only")
	ErrLiveGA             = errors.New("standing zones require automatic assignment and event or zone pricing after sales open")
	// ErrZoneInUse is returned when a zone has held, reserved or sold seats, so
	// it must stay as it is.
	ErrZoneInUse = errors.New("zone has held, reserved or sold seats and cannot be changed")
	// ErrZoneHasRecords is returned when a change would remove seats that
	// reservation records, of any status, still point at.
	ErrZoneHasRecords = errors.New("zone has reservation records, so its seats cannot be removed")
	// ErrPriceTierNotInPlan is returned when a new zone names a price tier that
	// does not exist or belongs to another plan.
	ErrPriceTierNotInPlan = errors.New("priceTierId is not a price tier of this plan")
	// ErrZoneSize is returned when a change would leave a zone with no seats.
	ErrZoneSize = errors.New("a seated zone needs at least 1 row and 1 column; a ga zone needs a columnCount (headcount) of at least 1")
	// ErrGAInZonePricing refuses unsupported combinations of GA and pricing mode.
	// The text API clients already receive, so its punctuation stays.
	ErrGAInZonePricing = errors.New("GA sections are not allowed in section/seat pricing plans. Create a separate GA ticket instead.") //nolint:staticcheck
	// ErrPlanHasNoSeats refuses activation of a plan whose zones hold nobody.
	ErrPlanHasNoSeats = errors.New("plan must have at least one seat before activation")
)

// ZoneRef names a zone in an error answer.
type ZoneRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// UnpricedZonesError refuses activation of a plan priced per zone and lists
// every zone that still has no price.
type UnpricedZonesError struct{ Zones []ZoneRef }

func (e *UnpricedZonesError) Error() string {
	names := make([]string, len(e.Zones))
	for i, z := range e.Zones {
		names[i] = z.Name
	}
	return "every zone needs a price before activation: " + strings.Join(names, ", ")
}

// Capacity is how many people a zone holds. A GA zone's headcount is its column
// count; its row count is not used.
func (s *Section) Capacity() int {
	if s.Type == SectionTypeGA {
		return s.ColumnCount
	}
	return s.RowCount * s.ColumnCount
}

// CheckActivation uses the default manual assignment rules.
func CheckActivation(status PlanStatus, pricingMode string, zones []*Section) error {
	return CheckPlanActivation(status, pricingMode, "manual", zones)
}

// CheckPlanActivation applies pricing rules on first opening only. Legacy
// paused plans may already have unpriced zones selling at the ticket price.
func CheckPlanActivation(status PlanStatus, pricingMode, assignmentMode string, zones []*Section) error {
	allowGA := pricingMode == "single" || (pricingMode == "section" && assignmentMode == "auto")
	total := 0
	for _, z := range zones {
		if status == PlanStatusDraft && !allowGA && z.Type == SectionTypeGA {
			return ErrGAInZonePricing
		}
		total += z.Capacity()
	}
	if len(zones) == 0 {
		return ErrPlanHasNoSections
	}
	if total == 0 {
		return ErrPlanHasNoSeats
	}
	if status == PlanStatusDraft && pricingMode == "section" {
		return CheckZonePrices(zones)
	}
	return nil
}

// CheckZonePrices returns an UnpricedZonesError naming every zone without a
// price, or nil when all have one.
func CheckZonePrices(zones []*Section) error {
	var unpriced []ZoneRef
	for _, z := range zones {
		if z.PriceTierID == "" {
			unpriced = append(unpriced, ZoneRef{ID: z.ID, Name: z.Name})
		}
	}
	if len(unpriced) > 0 {
		return &UnpricedZonesError{Zones: unpriced}
	}
	return nil
}

// PriceChange says what to do with a zone's price. Set false leaves it alone.
// With Set true, a nil Price makes the zone unpriced and "0" makes it free.
type PriceChange struct {
	Set   bool
	Price *string
}

// NewZone is a zone to add to a plan.
type NewZone struct {
	Section      Section
	Price        *string // nil keeps Section.PriceTierID (which may be empty)
	DisplayOrder *int    // nil places the zone last
}

// ZoneChanges is a partial update; nil fields keep their stored value.
type ZoneChanges struct {
	Name         *string
	Type         *SectionType
	RowCount     *int
	ColumnCount  *int
	DisplayOrder *int
	Price        PriceChange
}

// ZoneRepository changes the zones of a plan. Each call is one transaction
// that locks the plan row, so it cannot interleave with activation. A zone
// named under the wrong plan is ErrSectionNotFound.
type ZoneRepository interface {
	ReplacePausedPlan(ctx context.Context, planID, ticketID string) (string, error)
	ZoneSeats(ctx context.Context, planID, sectionID string) ([]ZoneSeat, error)
	SetClosed(ctx context.Context, planID, sectionID string, ids []string, all, closed bool) (SeatChanges, error)
	CreateZone(ctx context.Context, z NewZone) (*Section, error)
	UpdateZone(ctx context.Context, planID, sectionID string, c ZoneChanges) (before, after *Section, err error)
	DuplicateZone(ctx context.Context, planID, sectionID, name string) (*Section, error)
	// DeleteZone also removes the zone's node from the saved layout.
	DeleteZone(ctx context.Context, planID, sectionID string) (*Section, error)
}

// ZoneSeat deliberately omits buyer and hold details.
type ZoneSeat struct {
	ID           string     `json:"id"`
	Label        string     `json:"label"`
	RowLabel     string     `json:"rowLabel"`
	ColumnNumber int        `json:"columnNumber"`
	Status       SeatStatus `json:"status"`
}

type SeatChanges struct {
	Changed int        `json:"changed"`
	Skipped []ZoneSeat `json:"skipped"`
}
