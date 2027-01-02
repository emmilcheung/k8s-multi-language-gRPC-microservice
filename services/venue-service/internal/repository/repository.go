// Package repository defines the domain types and repository interfaces for venue-service.
package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// ── Sentinel errors ───────────────────────────────────────────────────────────

var (
	ErrVenueNotFound       = errors.New("venue not found")
	ErrPlanNotFound        = errors.New("seating plan not found")
	ErrSectionNotFound     = errors.New("section not found")
	ErrSeatNotFound        = errors.New("seat not found")
	ErrReservationNotFound = errors.New("seat reservation not found")

	ErrPlanAlreadyActive      = errors.New("seating plan is already active")
	ErrPlanNotActive          = errors.New("seating plan is not active")
	ErrPlanNotAttached        = errors.New("seating plan is not attached to a ticket")
	ErrPlanHasNoSections      = errors.New("seating plan has no purchasable sections")
	ErrSeatNotAvailable       = errors.New("one or more seats are not available")
	ErrSeatNotHeldByUser      = errors.New("seat is not held by the requesting user")
	ErrSeatLimitExceeded      = errors.New("per-buyer seat limit reached for this plan")
	ErrReservationConflict    = errors.New("reservation is in a terminal state (SOLD) and cannot be modified")
	ErrReservationAlreadyDone = errors.New("reservation is already in the requested state (idempotent)")
	ErrVersionConflict        = errors.New("optimistic concurrency conflict: version mismatch")
)

// ── Enumerations ──────────────────────────────────────────────────────────────

type PlanStatus string

const (
	PlanStatusDraft    PlanStatus = "draft"
	PlanStatusActive   PlanStatus = "active"
	PlanStatusInactive PlanStatus = "inactive"
)

type SeatStatus string

const (
	SeatStatusAvailable SeatStatus = "AVAILABLE"
	SeatStatusHeld      SeatStatus = "HELD"
	SeatStatusReserved  SeatStatus = "RESERVED"
	SeatStatusSold      SeatStatus = "SOLD"
	SeatStatusBlocked   SeatStatus = "BLOCKED"
)

type ReservationStatus string

const (
	ReservationStatusReserved ReservationStatus = "RESERVED"
	ReservationStatusReleased ReservationStatus = "RELEASED"
	ReservationStatusSold     ReservationStatus = "SOLD"
	ReservationStatusExpired  ReservationStatus = "EXPIRED"
)

type SectionType string

const (
	SectionTypeSeated SectionType = "seated"
	SectionTypeGA     SectionType = "ga"
)

// ── Domain types ──────────────────────────────────────────────────────────────

// Venue represents a physical or virtual event location.
type Venue struct {
	ID          string `db:"id"          json:"id"`
	OrganizerID string `db:"organizer_id" json:"organizerId"`
	Name        string `db:"name"         json:"name"`
	Capacity    int    `db:"capacity"     json:"capacity"`
	Timezone    string `db:"timezone"     json:"timezone"`
	Address     string `db:"address"      json:"address"`
	// Status is VenueStatusUnverified until a platform admin verifies the venue.
	Status string `db:"status" json:"status"`
	// CreatedByAccountID is the organizer account that created the venue; empty
	// for venues created before accounts existed and not yet backfilled.
	CreatedByAccountID string    `db:"created_by_account_id" json:"createdByAccountId,omitempty"`
	CreatedAt          time.Time `db:"created_at"   json:"createdAt"`
	UpdatedAt          time.Time `db:"updated_at"   json:"updatedAt"`
}

// Venue verification states.
const (
	VenueStatusUnverified = "UNVERIFIED"
	VenueStatusVerified   = "VERIFIED"
)

// SeatingPlan links a set of sections to a specific ticket.
// ticket_id is required and must be set at creation (ticket-first model).
type SeatingPlan struct {
	ReplacesPlanID   string     `db:"-" json:"replacesPlanId,omitempty"`
	ID               string     `db:"id"               json:"id"`
	VenueID          string     `db:"venue_id"         json:"venueId"`
	TicketID         string     `db:"ticket_id"        json:"ticketId"` // required at creation
	OrganizerID      string     `db:"organizer_id"     json:"organizerId"`
	Name             string     `db:"name"             json:"name"`
	Status           PlanStatus `db:"status"           json:"status"`
	MaxSeatsPerOrder int        `db:"max_seats_per_order" json:"maxSeatsPerOrder"`
	// LayoutJSON stores the 2-D canvas layout for the seating plan editor.
	// It is a free-form JSON blob (section node positions + row offsets).
	LayoutJSON     json.RawMessage `db:"layout_json"      json:"layoutJson"`
	AssignmentMode string          `db:"assignment_mode"  json:"assignmentMode"` // "manual" or "auto"
	PricingMode    string          `db:"pricing_mode"     json:"pricingMode"`    // "single", "section", or "seat"
	Sections       []*Section      `json:"sections,omitempty"`
	// TotalCapacity is the computed sum of all section capacities (rowCount * columnCount).
	// Populated when sections are loaded.
	TotalCapacity int       `json:"totalCapacity"` // computed, not persisted
	Version       int       `db:"version"         json:"version"`
	CreatedAt     time.Time `db:"created_at"      json:"createdAt"`
	UpdatedAt     time.Time `db:"updated_at"      json:"updatedAt"`
}

// PlanChanges lists the editable plan fields; nil means "leave unchanged".
type PlanChanges struct {
	Name             *string
	MaxSeatsPerOrder *int
	AssignmentMode   *string // "manual" or "auto"
	PricingMode      *string // "single", "section" or "seat"
}

// VenueSection is a reusable seating layout template attached to a venue.
// It defines the physical structure (rows, columns, capacity) but carries no
// inventory state.  When a seating plan is provisioned for an event, each
// VenueSection is cloned into a plan-scoped Section with its own seat rows.
type VenueSection struct {
	ID           string      `db:"id"            json:"id"`
	VenueID      string      `db:"venue_id"      json:"venueId"`
	Name         string      `db:"name"          json:"name"`
	Type         SectionType `db:"type"          json:"type"`
	RowCount     int         `db:"row_count"     json:"rowCount"`
	ColumnCount  int         `db:"column_count"  json:"columnCount"`
	PositionJSON string      `db:"position_json" json:"positionJson"` // raw JSON blob for canvas placement
	DisplayOrder int         `db:"display_order" json:"displayOrder"`
	CreatedAt    time.Time   `db:"created_at"    json:"createdAt"`
	UpdatedAt    time.Time   `db:"updated_at"    json:"updatedAt"`
}

// SectionAvailability is the buyer's zone summary without individual places.
type SectionAvailability struct {
	Type           SectionType
	Price          *string
	ID             string
	Name           string
	AvailableSeats int
}

// Section is a named group of seats inside a seating plan.
type Section struct {
	Skipped     []ZoneSeat  `db:"-" json:"skipped,omitempty"`
	ID          string      `db:"id"              json:"id"`
	PlanID      string      `db:"plan_id"         json:"planId"`
	Name        string      `db:"name"            json:"name"`
	Type        SectionType `db:"type"            json:"type"`
	RowCount    int         `db:"row_count"       json:"rowCount"`
	ColumnCount int         `db:"column_count"    json:"columnCount"`
	PriceTierID string      `db:"price_tier_id"   json:"priceTierId,omitempty"`
	// Price is the price of the section's tier; nil means unpriced, "0.00" free.
	Price        *string   `db:"-"              json:"price"`
	DisplayOrder int       `db:"display_order"  json:"displayOrder"`
	CreatedAt    time.Time `db:"created_at"      json:"createdAt"`
	UpdatedAt    time.Time `db:"updated_at"      json:"updatedAt"`
}

// PriceTier defines a named price level within a seating plan.
type PriceTier struct {
	ID        string    `db:"id"         json:"id"`
	PlanID    string    `db:"plan_id"    json:"planId"`
	Name      string    `db:"name"       json:"name"`
	Price     string    `db:"price"      json:"price"` // decimal string (e.g. "75.00")
	CreatedAt time.Time `db:"created_at" json:"createdAt"`
}

// Seat is a single bookable seat inside a section.
type Seat struct {
	ID           string     `db:"id"                  json:"id"`
	SectionID    string     `db:"section_id"          json:"sectionId"`
	PlanID       string     `db:"plan_id"             json:"planId"`
	PriceTierID  string     `db:"price_tier_id"       json:"priceTierId"`
	SeatLabel    string     `db:"seat_label"          json:"seatLabel"`
	RowLabel     string     `db:"row_label"           json:"rowLabel"`
	ColumnNumber int        `db:"column_number"       json:"columnNumber"`
	Status       SeatStatus `db:"status"              json:"status"`
	HeldBy       string     `db:"held_by"             json:"heldBy,omitempty"`
	HeldUntil    *time.Time `db:"held_until"          json:"heldUntil,omitempty"`
	Attributes   string     `db:"attributes"          json:"attributes"` // JSON blob
	Version      int        `db:"version"             json:"version"`
	CreatedAt    time.Time  `db:"created_at"          json:"createdAt"`
	UpdatedAt    time.Time  `db:"updated_at"          json:"updatedAt"`
}

// SeatReservation is the durable reservation ledger entry for a group of seats.
// This is the source of truth for idempotent operations.
type SeatReservation struct {
	// GAQuantity bounds automatic standing selection. Zero keeps seated block selection.
	GAQuantity int32                 `db:"-" json:"-"`
	ID         string                `db:"id"          json:"id"`
	PlanID     string                `db:"plan_id"     json:"planId"`
	TicketID   string                `db:"ticket_id"   json:"ticketId"`
	OrderID    string                `db:"order_id"    json:"orderId,omitempty"` // set after order creation
	UserID     string                `db:"user_id"     json:"userId"`
	SectionID  string                `db:"section_id"  json:"sectionId,omitempty"`
	Status     ReservationStatus     `db:"status"      json:"status"`
	ExpiresAt  *time.Time            `db:"expires_at"  json:"expiresAt,omitempty"`
	CreatedAt  time.Time             `db:"created_at"  json:"createdAt"`
	UpdatedAt  time.Time             `db:"updated_at"  json:"updatedAt"`
	Items      []SeatReservationItem `db:"-"       json:"items,omitempty"`
}

// SeatReservationItem is one seat row within a SeatReservation.
type SeatReservationItem struct {
	ReservationID string `db:"reservation_id" json:"reservationId"`
	SeatID        string `db:"seat_id"        json:"seatId"`
	SectionID     string `db:"section_id"     json:"sectionId"`
	Price         string `db:"price"          json:"price"` // snapshot at reservation time
	SeatLabel     string `db:"seat_label"     json:"seatLabel"`
}

// ── Repository interfaces ─────────────────────────────────────────────────────

// PassRevocation is attendance-service's word that the unused passes of a
// refunded order can no longer be used to enter.
type PassRevocation struct {
	OrderID      string
	UsedQuantity int      // passes already used to enter
	UsedSeatIDs  []string // the seats of those passes
	UsedUnknown  bool     // a used pass cannot be tied to its seat
}

// ReturnOutcome says what a revocation did to the order's places.
type ReturnOutcome string

const (
	// ReturnPending: no sold reservation for the order yet, or none at all.
	ReturnPending ReturnOutcome = "pending"
	// ReturnApplied: every place that was not used has been returned.
	ReturnApplied ReturnOutcome = "returned"
	// ReturnKeptUnknown: which places were used is unknown, so all stay sold.
	ReturnKeptUnknown ReturnOutcome = "kept_unknown"
	// ReturnKeptMismatch: the numbers do not fit the order, so all stay sold.
	ReturnKeptMismatch ReturnOutcome = "kept_mismatch"
)

// ReturnedSeat is a returned seat, the reservation it was returned from and its
// status in PostgreSQL now.
type ReturnedSeat struct {
	ID            string
	ReservationID string
	Status        SeatStatus
}

// SeatMirror copies the state of returned seats to the hot path. It runs while
// those seats are locked in PostgreSQL, so their status cannot change under it.
type SeatMirror func(ctx context.Context, planID string, seats []ReturnedSeat) error

// ErrReturnDeferred: the revocation is stored but could not be applied yet.
var ErrReturnDeferred = errors.New("revocation stored, return deferred")

// VenueSectionRepository manages the seating layout template for a venue.
type VenueSectionRepository interface {
	Create(ctx context.Context, vs *VenueSection) error
	FindByID(ctx context.Context, id string) (*VenueSection, error)
	ListByVenue(ctx context.Context, venueID string) ([]*VenueSection, error)
	Update(ctx context.Context, vs *VenueSection) error
	Delete(ctx context.Context, id, venueID string) error
}

// VenueRepository manages venue CRUD.
type VenueRepository interface {
	Create(ctx context.Context, v *Venue) error
	FindByID(ctx context.Context, id string) (*Venue, error)
	ListByOrganizer(ctx context.Context, organizerID string) ([]*Venue, error)
	Update(ctx context.Context, v *Venue) error
	Ping(ctx context.Context) error
}

// PlanRepository manages seating plan CRUD and lifecycle transitions.
type PlanRepository interface {
	Create(ctx context.Context, p *SeatingPlan) error
	FindByID(ctx context.Context, id string) (*SeatingPlan, error)
	// FindByIDs fetches multiple seating plans in a single query, returning them
	// in the same order as the input ids.  Missing plans are nil at the
	// corresponding index.
	FindByIDs(ctx context.Context, ids []string) ([]*SeatingPlan, error)
	ListByVenue(ctx context.Context, venueID, organizerID string) ([]*SeatingPlan, error)
	ListByTicket(ctx context.Context, ticketID, organizerID string) ([]*SeatingPlan, error)
	ListActivePlans(ctx context.Context) ([]*SeatingPlan, error)
	Activate(ctx context.Context, planID string, expectedVersion int) error
	Deactivate(ctx context.Context, planID, organizerID string) error
	// Update writes the supplied changes to the plan owned by organizerID and
	// returns the plan as it was just before and just after that write. A field
	// left nil keeps whatever is stored when the write happens, so concurrent
	// updates of different fields do not undo each other.
	Update(ctx context.Context, planID, organizerID string, changes PlanChanges) (before, after *SeatingPlan, err error)
	// SaveLayout persists the free-form layout_json blob for the given plan.
	// Only allowed while the plan is in 'draft' status.
	SaveLayout(ctx context.Context, planID, organizerID string, layoutJSON json.RawMessage) error
}

// SectionRepository manages section and seat CRUD inside a plan.
type SectionRepository interface {
	CreateSection(ctx context.Context, s *Section) error
	FindSectionByID(ctx context.Context, id string) (*Section, error)
	ListSectionsByPlan(ctx context.Context, planID string) ([]*Section, error)
	UpsertSeat(ctx context.Context, seat *Seat) error

	// ProvisionFromVenue clones venue_sections for venueID into plan-scoped sections
	// and bulk-generates seat rows for each.  Idempotent: does nothing if the plan
	// already has sections.  Returns the number of sections cloned.
	ProvisionFromVenue(ctx context.Context, planID, venueID string) (int, error)

	// BulkInsertSeats auto-generates seat rows for a newly created section.
	// For seated sections it generates rowCount × columnCount seats labelled R{r}S{c}.
	// For GA sections it generates columnCount capacity-marker seats labelled GA{i}.
	// priceTierID is optional; pass "" to leave price_tier_id NULL.
	BulkInsertSeats(ctx context.Context, sectionID, planID, sectionType, priceTierID string, rowCount, columnCount int) error
	FindSeatsBySection(ctx context.Context, sectionID string) ([]*Seat, error)
	FindSeatsByIDs(ctx context.Context, seatIDs []string) ([]*Seat, error)
	GetAvailableSeatsInSection(ctx context.Context, sectionID string) ([]*Seat, error)

	// HoldSeats atomically transitions seats AVAILABLE → HELD for the given user.
	// Fails with ErrSeatNotAvailable if any seat is not AVAILABLE.
	// maxPerUser > 0 caps the seats the user may have on planID (live holds,
	// reserved and sold) and fails with ErrSeatLimitExceeded; 0 means no cap.
	HoldSeats(ctx context.Context, planID string, seatIDs []string, userID string, expiresAt time.Time, maxPerUser int) error

	// ReleaseHold releases any HELD seats back to AVAILABLE if held by userID.
	ReleaseHold(ctx context.Context, seatIDs []string, userID string) error

	// ReserveSeats atomically transitions HELD/AVAILABLE seats → RESERVED within a transaction.
	// Returns ErrSeatNotAvailable if any seat cannot be reserved.
	ReserveSeats(ctx context.Context, seatIDs []string, reservationID string) error

	// ReleaseReservedSeats transitions RESERVED seats → AVAILABLE.
	ReleaseReservedSeats(ctx context.Context, seatIDs []string) error

	// SellSeats transitions RESERVED seats → SOLD (terminal).
	SellSeats(ctx context.Context, seatIDs []string) error
}

// SeatChooser picks seat IDs from a section's free seats.
type SeatChooser func(available []*Seat) ([]string, error)

// ReservationRepository manages the durable seat reservation ledger.
type ReservationRepository interface {
	// CreateReservation writes the reservation + items atomically.
	// The caller is responsible for ensuring seats are already RESERVED.
	CreateReservation(ctx context.Context, r *SeatReservation) error

	FindReservationByID(ctx context.Context, id string) (*SeatReservation, error)

	// AtomicReserveAndCreate locks the given seats, transitions them from
	// HELD/AVAILABLE → RESERVED, and writes the reservation header + items in a
	// single PostgreSQL transaction.
	//
	// r.ID must be pre-populated by the caller (the caller-supplied reservationId).
	// r.Items is populated with the snapshotted seat data (label, price) on success.
	// ticketBasePrice is the ticket's base price (decimal string, e.g. "25.50"),
	// used as the final fallback if no seat or section price tier is assigned.
	//
	// Returns ErrSeatNotAvailable if any seat cannot be reserved (wrong status,
	// still held by a different user than r.UserID, or not found).  Returns ErrReservationAlreadyDone if r.ID already exists in the
	// ledger (idempotency guard under concurrent retries).
	// maxPerUser applies the same per-buyer cap as HoldSeats.
	AtomicReserveAndCreate(ctx context.Context, seatIDs []string, r *SeatReservation, ticketBasePrice string, maxPerUser int) error
	// AutoAssignAndCreate chooses free seats in r.SectionID and reserves them as
	// one step, one request per section at a time.
	AutoAssignAndCreate(ctx context.Context, r *SeatReservation, ticketBasePrice string, maxPerUser int, choose SeatChooser) error

	// ReleaseReservation transitions RESERVED → RELEASED and restores seats to AVAILABLE.
	// Idempotent: RELEASED reservations return success.
	// Returns ErrReservationConflict if already SOLD.
	ReleaseReservation(ctx context.Context, reservationID, reason string) error

	// FinalizeReservation transitions RESERVED → SOLD and records the orderId.
	// Idempotent: SOLD reservations return success.
	// Returns ErrReservationConflict if RELEASED, unless the order's places were
	// returned after the sale, which counts as already done.
	FinalizeReservation(ctx context.Context, reservationID, orderID string) error

	// ReturnOrderPlaces stores the revocation, once per order, and returns the
	// order's unused places if they are sold. mirror may be nil.
	ReturnOrderPlaces(ctx context.Context, n PassRevocation, mirror SeatMirror) (ReturnOutcome, error)
	// FinishOrderReturns applies stored revocations whose places are now sold and
	// repeats the mirror write until settle has passed since the return.
	FinishOrderReturns(ctx context.Context, settle time.Duration, mirror SeatMirror) error
}

// PlanOffer describes sellable sections without reading individual seats.
type PlanOffer struct {
	PlanID            string
	LowestZonePrice   string
	SellsAtEventPrice bool
}
