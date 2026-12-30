package repository

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/acme/ticket-service/internal/audit"
	"github.com/acme/ticket-service/internal/cache"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.uber.org/zap"
)

// EncodeCursor encodes a (createdAt, id) pair as a compound cursor string.
func EncodeCursor(createdAt time.Time, id string) string {
	return fmt.Sprintf("%d:%s", createdAt.UnixMilli(), id)
}

// parseCursor decodes a compound cursor produced by EncodeCursor.
func parseCursor(after string) (ms int64, id string, ok bool) {
	return ParseCursor(after)
}

// ParseCursor is the exported variant of parseCursor for use by callers outside
// this package (e.g. the GraphQL resolver and its tests). Returns ok=false for
// any cursor that is not of the form "<unixMilli>:<id>" — including os:-prefixed
// OpenSearch cursors.
func ParseCursor(after string) (ms int64, id string, ok bool) {
	idx := strings.IndexByte(after, ':')
	if idx < 1 || idx == len(after)-1 || strings.Contains(after[idx+1:], ":") {
		return 0, "", false
	}
	ms, err := strconv.ParseInt(after[:idx], 10, 64)
	if err != nil {
		return 0, "", false
	}
	return ms, after[idx+1:], true
}

// TicketEvent is the event sub-document stored within a Ticket, containing event metadata.
// This denormalized structure allows sellers to associate every ticket with event details
// that buyers see on listings and in order confirmations without requiring cross-service joins.
// WS8: Event metadata added to support ticketing platform revamp.
type TicketEvent struct {
	Title        string     `bson:"title"`                   // e.g. "Taylor Swift – Eras Tour"
	Description  string     `bson:"description,omitempty"`   // optional event description
	StartsAt     time.Time  `bson:"starts_at"`               // required; event start time
	EndsAt       *time.Time `bson:"ends_at,omitempty"`       // optional; event end time
	ImageURL     string     `bson:"image_url,omitempty"`     // optional; event poster/banner
	VenueName    string     `bson:"venue_name,omitempty"`    // denormalized from venue-service
	VenueAddress string     `bson:"venue_address,omitempty"` // denormalized from venue-service
}

// Ticket is the domain model stored in MongoDB.
//
// Quota fields were added as part of the N-seat quota enhancement.
// The Price field migrates from float64 to decimal string to avoid precision drift
// on purchase paths. The OrderID field is kept for backward compatibility during
// rollout but is no longer the primary reservation mechanism.
//
// SeatingPlanID: when non-empty the ticket is a "seated" ticket linked
// to a venue-service seating plan. Seated tickets bypass the GA quota path —
// inventory is managed by the venue-service seat reservation instead.
//
// TicketType (WS3): denormalizes the assignment mode from the linked seating plan.
// Valid values: "GA", "SEATED_MANUAL", "SEATED_AUTO". Empty string on create;
// populated when ticket is attached to a plan.
//
// Category: event category enum value (CONCERT, SPORTS, COMEDY, THEATRE, FESTIVAL, OTHER).
// Defaults to OTHER when missing for backward compatibility.
type Ticket struct {
	ID            string              `bson:"_id"`
	Title         string              `bson:"title"`
	Price         string              `bson:"price"` // decimal string; migrated from float64
	UserID        string              `bson:"userId"`
	AccountID     string              `bson:"accountId,omitempty"`     // owning organizer account; empty until backfilled
	OrderID       string              `bson:"orderId,omitempty"`       // deprecated: kept for backward compat during migration
	SeatingPlanID string              `bson:"seatingPlanId,omitempty"` // Venue seating plan UUID; empty = GA ticket
	TicketType    string              `bson:"ticket_type,omitempty"`   // WS3: "GA" | "SEATED_MANUAL" | "SEATED_AUTO"
	Category      string              `bson:"category,omitempty"`      // event category; defaults to OTHER
	Quota         int                 `bson:"quota"`                   // total available inventory (GA tickets only)
	Reserved      int                 `bson:"reserved"`                // currently held by active reservations
	Sold          int                 `bson:"sold"`                    // permanently sold units
	MaxPerUser    int                 `bson:"maxPerUser"`              // per-user purchase cap
	Version       int                 `bson:"version"`
	CreatedAt     time.Time           `bson:"createdAt"`
	UpdatedAt     time.Time           `bson:"updatedAt"`
	Event         *TicketEvent        `bson:"event,omitempty"` // WS8: nullable; old tickets have nil
	Outbox        []TicketOutboxEvent `bson:"outbox,omitempty" json:"-"`
	PendingOutbox []TicketOutboxEvent `bson:"-" json:"-"`

	// Tickets are created before their plan is attached. Preserve the difference
	// between an explicit limit of one and the unzoned GA default across requests.
	DefaultedMaxPerUser bool `bson:"defaultedMaxPerUser,omitempty" json:",omitempty"`
}

// OutboxEventType identifies the durable ticket event queued for relay.
type OutboxEventType string

const (
	OutboxEventTypeTicketCreated OutboxEventType = "tickets.ticket.created"
	OutboxEventTypeTicketUpdated OutboxEventType = "tickets.ticket.updated"
)

// TicketOutboxPayload is the durable Kafka payload written with the ticket mutation.
type TicketOutboxPayload struct {
	ID            string              `bson:"id"`
	Title         string              `bson:"title"`
	Price         string              `bson:"price"`
	UserID        string              `bson:"userId"`
	SeatingPlanID string              `bson:"seatingPlanId,omitempty"`
	TicketType    string              `bson:"ticketType,omitempty"`
	Quota         int                 `bson:"quota"`
	Reserved      int                 `bson:"reserved"`
	Sold          int                 `bson:"sold"`
	MaxPerUser    int                 `bson:"maxPerUser"`
	Version       int                 `bson:"version"`
	Event         *TicketOutboxDetail `bson:"event,omitempty"`
	Category      string              `bson:"category,omitempty"`
	CreatedAt     time.Time           `bson:"createdAt"`
}

// TicketOutboxDetail stores optional event metadata in durable form.
type TicketOutboxDetail struct {
	Title        string `bson:"title,omitempty"`
	Description  string `bson:"description,omitempty"`
	StartsAt     string `bson:"startsAt"`
	EndsAt       string `bson:"endsAt,omitempty"`
	ImageURL     string `bson:"imageUrl,omitempty"`
	VenueName    string `bson:"venueName,omitempty"`
	VenueAddress string `bson:"venueAddress,omitempty"`
}

// TicketOutboxEvent is a durable relay record embedded in the ticket document.
type TicketOutboxEvent struct {
	ID            string              `bson:"id" json:"-"`
	Type          OutboxEventType     `bson:"type" json:"-"`
	Payload       TicketOutboxPayload `bson:"payload" json:"-"`
	Attempts      int                 `bson:"attempts" json:"-"`
	NextAttemptAt time.Time           `bson:"nextAttemptAt" json:"-"`
	CreatedAt     time.Time           `bson:"createdAt" json:"-"`
	ClaimToken    string              `bson:"claimToken,omitempty" json:"-"`
	LeaseUntil    *time.Time          `bson:"leaseUntil,omitempty" json:"-"`
	LastError     string              `bson:"lastError,omitempty" json:"-"`
	// Audit rides in the same single-document update as the event; the relay
	// writes it to audit_log keyed by ID, so a replayed event writes it once.
	Audit *audit.Entry `bson:"audit,omitempty" json:"-"`
}

// RecordAudit attaches an audit entry to the event, so it commits in the same
// document update as the change that produced the event. Personal data is
// blanked here, before it is stored anywhere.
func (e *TicketOutboxEvent) RecordAudit(entry audit.Entry) {
	if entry.At.IsZero() {
		entry.At = time.Now().UTC()
	}
	redacted := entry.Redacted()
	e.Audit = &redacted
}

// ClaimedOutboxEvent is a flattened relay work item claimed from a ticket document.
type ClaimedOutboxEvent struct {
	TicketID string
	Event    TicketOutboxEvent
}

// NewTicketOutboxEvent creates a durable outbox entry ready for relay.
func NewTicketOutboxEvent(eventType OutboxEventType, payload TicketOutboxPayload) TicketOutboxEvent {
	now := time.Now().UTC()
	return TicketOutboxEvent{
		ID:            uuid.NewString(),
		Type:          eventType,
		Payload:       payload,
		NextAttemptAt: now,
		CreatedAt:     now,
	}
}

func normalizePendingOutboxEvent(ticket *Ticket, event *TicketOutboxEvent) {
	event.Payload.ID = ticket.ID
	event.Payload.Title = ticket.Title
	event.Payload.Price = ticket.Price
	event.Payload.UserID = ticket.UserID
	event.Payload.SeatingPlanID = ticket.SeatingPlanID
	event.Payload.TicketType = ticket.TicketType
	event.Payload.Quota = ticket.Quota
	event.Payload.Reserved = ticket.Reserved
	event.Payload.Sold = ticket.Sold
	event.Payload.MaxPerUser = ticket.MaxPerUser
	event.Payload.Version = ticket.Version
	event.Payload.Category = ticket.Category
	event.Payload.CreatedAt = ticket.CreatedAt
	if ticket.Event != nil && event.Payload.Event == nil {
		var endsAt string
		if ticket.Event.EndsAt != nil {
			endsAt = ticket.Event.EndsAt.Format(time.RFC3339)
		}
		event.Payload.Event = &TicketOutboxDetail{
			Title:        ticket.Event.Title,
			Description:  ticket.Event.Description,
			StartsAt:     ticket.Event.StartsAt.Format(time.RFC3339),
			EndsAt:       endsAt,
			ImageURL:     ticket.Event.ImageURL,
			VenueName:    ticket.Event.VenueName,
			VenueAddress: ticket.Event.VenueAddress,
		}
	}
}

// ReservationStatus represents the lifecycle state of a TicketReservation.
type ReservationStatus string

const (
	ReservationStatusReserved ReservationStatus = "RESERVED"
	ReservationStatusReleased ReservationStatus = "RELEASED"
	ReservationStatusSold     ReservationStatus = "SOLD"
	ReservationStatusExpired  ReservationStatus = "EXPIRED"
)

// TicketReservation is the durable reservation ledger entry stored in MongoDB.
// Keyed by reservationId (caller-generated UUID) for idempotent retries.
type TicketReservation struct {
	ID       string            `bson:"_id"` // reservationId (UUID, caller-generated)
	TicketID string            `bson:"ticketId"`
	OrderID  string            `bson:"orderId,omitempty"` // populated on FinalizeReservation
	UserID   string            `bson:"userId"`
	Quantity int               `bson:"quantity"`
	Status   ReservationStatus `bson:"status"`
	// HoldToken ties the row to the CreateReservation attempt that wrote it;
	// AbortToken marks a terminal row written by recovery for an attempt that
	// never committed. Both are empty on rows written by older versions.
	HoldToken  string `bson:"holdToken,omitempty"`
	AbortToken string `bson:"abortToken,omitempty"`
	// EndToken names the pending end (see mongo_reservation_end.go) whose
	// transition made the row RELEASED or SOLD, and is empty on rows ended by
	// older versions, whose counter update is never repeated. EndEpoch and
	// EndAborted fence rejected attempts so they can never end the row: EndEpoch
	// is one fixed-size number; EndAborted is the token list of older replicas,
	// which gains entries only while they run. Ending the row removes the list.
	EndToken   string   `bson:"endToken,omitempty"`
	EndEpoch   int64    `bson:"endEpoch,omitempty"`
	EndAborted []string `bson:"endAborted,omitempty"`
	// ReturnToken and ReturnQuantity record the places a refund gives back from
	// a SOLD row, and ReturnEpoch fences attempts to record them; see
	// mongo_pass_returns.go.
	ReturnToken    string     `bson:"returnToken,omitempty"`
	ReturnQuantity int        `bson:"returnQuantity,omitempty"`
	ReturnEpoch    int64      `bson:"returnEpoch,omitempty"`
	ExpiresAt      *time.Time `bson:"expiresAt,omitempty"` // nil means no expiry
	CreatedAt      time.Time  `bson:"createdAt"`
	UpdatedAt      time.Time  `bson:"updatedAt"`
}

// ErrTicketNotFound is returned when a ticket does not exist.
var ErrTicketNotFound = errors.New("ticket not found")

// ErrTicketReserved is returned when trying to update a reserved ticket.
var ErrTicketReserved = errors.New("ticket is reserved")

// ErrVersionConflict is returned when an OCC version mismatch is detected (ticket exists
// but was concurrently modified — the caller should retry with fresh data).
var ErrVersionConflict = errors.New("version conflict: ticket was modified concurrently")

// ErrInsufficientQuota is returned when a reserve request exceeds available inventory.
var ErrInsufficientQuota = errors.New("insufficient quota")

// ErrPerUserLimitExceeded is returned when the per-user reservation cap would be breached.
var ErrPerUserLimitExceeded = errors.New("per-user reservation limit exceeded")

// ReservationInactiveError is returned by CreateReservation when the create's
// own ledger row did commit but the reservation has already ended (released,
// finalized or expired) before the create could report back.
type ReservationInactiveError struct {
	ReservationID string
	Status        ReservationStatus
}

func (e *ReservationInactiveError) Error() string {
	return fmt.Sprintf("reservation %s is already %s", e.ReservationID, e.Status)
}

// ErrReservationNotFound is returned when a reservation ID does not exist.
var ErrReservationNotFound = errors.New("reservation not found")

// ErrReservationConflict is returned when an operation is invalid for the current reservation state.
var ErrReservationConflict = errors.New("reservation state conflict")

// ErrSeatedTicket is returned when a GA quota operation is attempted on a seated ticket.
// Seated tickets are managed exclusively by the venue-service reservation path.
var ErrSeatedTicket = errors.New("ticket is seated — use venue-service reservation path")

// ErrSeatingPlanAlreadyAttached is returned when a seating plan is attached to a ticket
// that already has one. Callers should detach first.
var ErrSeatingPlanAlreadyAttached = errors.New("ticket already has an attached seating plan")

// ErrOwnership is returned when the caller does not own the ticket.
// Distinct from service.ErrUnauthorized so that repository callers can check it
// without importing the service package.
var ErrOwnership = errors.New("caller does not own this ticket")

// Stored ticket_type values of seated tickets.
const (
	TicketTypeSeatedManual = "SEATED_MANUAL"
	TicketTypeSeatedAuto   = "SEATED_AUTO"
)

// PaginationParams controls cursor-based pagination for FindAll.
// After is an opaque compound cursor of the form "<createdAtUnixMilli>:<id>"
// representing the last ticket seen on the previous page (newest-first order).
// Limit is the maximum number of tickets to return (capped at 100; 0 means 20).
// AvailableOnly filters to show only available tickets: GA tickets with sold < quota,
// and SEATED tickets that are not fully booked.
// Search applies case-insensitive regex match on the title field.
// Categories keeps events of any of these category enum values; empty keeps all.
// MinPrice and MaxPrice filter by price range in whole dollars.
// Seated filters by ticket type: true keeps seated tickets (manual or auto
// assignment), false keeps the rest, nil keeps everything.
type PaginationParams struct {
	CatalogAt         time.Time // zero retains the full history for non-catalog callers
	Sort              string
	SortValue, SortID string
	MatchIDs          []string // nil for MongoDB matching
	LinkedOnly        bool     // price sort separately merges these live offers
	After             string   // compound cursor "<unixMilli>:<id>"; empty = start from beginning
	Limit             int      // max results per page
	AvailableOnly     bool     // if true, filter out sold-out tickets
	Search            string   // case-insensitive title search
	Categories        []string // keep any of these event categories
	MinPrice          *float64 // minimum price in dollars
	MaxPrice          *float64 // maximum price in dollars
	Seated            *bool    // ticket type filter
}

// TicketRepository defines the storage interface.
type TicketRepository interface {
	Create(ctx context.Context, t *Ticket) error
	FindByID(ctx context.Context, id string) (*Ticket, error)
	// FindByIDUncached reads the ticket straight from the source of truth,
	// never from or into a cache. Use it where counters must be current (the
	// remaining quota right after a reservation); FindByID may be stale.
	FindByIDUncached(ctx context.Context, id string) (*Ticket, error)
	// FindByIDs fetches multiple tickets by primary key in a single round-trip.
	// The returned slice is in the same order as the input ids; missing tickets
	// are represented as nil at the corresponding index.
	FindByIDs(ctx context.Context, ids []string) ([]*Ticket, error)
	// FindAll returns a page of tickets ordered by createdAt descending (newest first).
	// Pass a zero-value PaginationParams for the first page with defaults.
	FindAll(ctx context.Context, p PaginationParams) ([]*Ticket, error)
	Update(ctx context.Context, t *Ticket) error

	// --- Deprecated single-unit reservation methods (kept for backward compat) ---

	// ReserveTicket sets the orderId on a ticket (idempotent).
	ReserveTicket(ctx context.Context, ticketID, orderID string) error
	// ReleaseTicket clears the orderId on a ticket (idempotent).
	ReleaseTicket(ctx context.Context, ticketID string) error

	// --- Quota-based reservation methods ---

	// CreateReservation atomically decrements the ticket's available counter and
	// writes a durable TicketReservation record. Returns ErrInsufficientQuota
	// if quota - reserved - sold < quantity, or ErrPerUserLimitExceeded if the
	// per-user cap would be breached.
	CreateReservation(ctx context.Context, r *TicketReservation) error

	// FindReservationByID returns the reservation for the given reservationId.
	FindReservationByID(ctx context.Context, reservationID string) (*TicketReservation, error)

	// ReleaseReservation transitions a RESERVED reservation to RELEASED and
	// increments the ticket's reserved counter back. Idempotent: releasing an
	// already-RELEASED reservation is a no-op success.
	ReleaseReservation(ctx context.Context, reservationID string) error

	// FinalizeReservation transitions a RESERVED reservation to SOLD, sets the
	// orderId on the reservation, and decrements reserved while incrementing sold
	// on the ticket document. Idempotent: finalizing an already-SOLD reservation
	// is a no-op success.
	FinalizeReservation(ctx context.Context, reservationID, orderID string) error

	Ping(ctx context.Context) error
	Close(ctx context.Context) error
}

// MongoTicketRepository implements TicketRepository against MongoDB.
type MongoTicketRepository struct {
	client       *mongo.Client
	collection   *mongo.Collection
	reservations *mongo.Collection
	auditLog     *mongo.Collection
	returns      *mongo.Collection
	onReturn     func(ctx context.Context, ticketID string)
	quota        cache.QuotaManager // optional; nil means no Redis quota gate
	log          *zap.Logger        // never nil; defaults to a no-op logger
	ownsClient   bool               // true when this repository dialled the client and may disconnect it
	followUp     time.Duration      // time each follow-up write of an ended reservation gets; 0 means postIncrementTimeout
}

// Option is a functional option for NewMongoTicketRepository.
type Option func(*MongoTicketRepository)

// WithQuotaManager attaches a Redis QuotaManager to the repository.
// When set, CreateReservation / ReleaseReservation / FinalizeReservation use
// Redis Lua scripts as the hot-path gate; Mongo remains the source of truth.
func WithQuotaManager(qm cache.QuotaManager) Option {
	return func(r *MongoTicketRepository) { r.quota = qm }
}

// WithFollowUpTimeout sets how long each follow-up write after a reservation
// ended (counter update, clean-up) may take. It exists so tests can use a short
// time; the default is postIncrementTimeout.
func WithFollowUpTimeout(d time.Duration) Option {
	return func(r *MongoTicketRepository) { r.followUp = d }
}

// WithLogger attaches a structured logger used to surface compensation and
// other non-fatal failures that would otherwise be swallowed.
func WithLogger(log *zap.Logger) Option {
	return func(r *MongoTicketRepository) {
		if log != nil {
			r.log = log
		}
	}
}

// NewMongoTicketRepository dials its own client and creates a repository that
// owns it. Callers that already hold a client should use
// NewMongoTicketRepositoryWithClient instead: a MongoDB client carries its own
// connection pool, so one per repository multiplies the pool by the number of
// repositories in the process.
func NewMongoTicketRepository(ctx context.Context, uri, dbName string, opts ...Option) (*MongoTicketRepository, error) {
	client, err := NewMongoClient(ctx, uri, DefaultMongoMaxPoolSize)
	if err != nil {
		return nil, err
	}

	repo, err := newMongoTicketRepository(ctx, client, dbName, true, opts...)
	if err != nil {
		_ = client.Disconnect(ctx)
		return nil, err
	}
	return repo, nil
}

// NewMongoTicketRepositoryWithClient creates a repository on a client the caller
// owns. Close does not disconnect it, because the caller may still be using it.
func NewMongoTicketRepositoryWithClient(ctx context.Context, client *mongo.Client, dbName string, opts ...Option) (*MongoTicketRepository, error) {
	return newMongoTicketRepository(ctx, client, dbName, false, opts...)
}

func newMongoTicketRepository(ctx context.Context, client *mongo.Client, dbName string, ownsClient bool, opts ...Option) (*MongoTicketRepository, error) {
	db := client.Database(dbName)
	coll := db.Collection("tickets")
	resvColl := db.Collection("ticket_reservations")

	// Enforce JSON schema validation on the tickets collection
	if err := ensureCollectionSchema(ctx, db, coll); err != nil {
		return nil, fmt.Errorf("ensure schema: %w", err)
	}

	// Enforce JSON schema validation on the reservations collection
	if err := ensureReservationCollectionSchema(ctx, db, resvColl); err != nil {
		return nil, fmt.Errorf("ensure reservation schema: %w", err)
	}

	// Create indexes for both collections
	if err := ensureIndexes(ctx, coll); err != nil {
		return nil, fmt.Errorf("ensure indexes: %w", err)
	}
	if err := ensureReservationIndexes(ctx, resvColl); err != nil {
		return nil, fmt.Errorf("ensure reservation indexes: %w", err)
	}

	auditColl := db.Collection("audit_log")
	if err := ensureAuditIndexes(ctx, auditColl); err != nil {
		return nil, fmt.Errorf("ensure audit indexes: %w", err)
	}
	returnColl := db.Collection("ticket_returns")
	if err := ensureReturnIndexes(ctx, returnColl); err != nil {
		return nil, fmt.Errorf("ensure pass return indexes: %w", err)
	}

	repo := &MongoTicketRepository{
		client:       client,
		collection:   coll,
		reservations: resvColl,
		auditLog:     auditColl,
		returns:      returnColl,
		log:          zap.NewNop(),
		ownsClient:   ownsClient,
	}
	for _, o := range opts {
		o(repo)
	}
	return repo, nil
}

func ensureCollectionSchema(ctx context.Context, db *mongo.Database, coll *mongo.Collection) error {
	validator := bson.D{
		// Only an attached automatic plan with an omitted buyer cap can
		// replace the initial GA default with the unlimited sentinel.
		{Key: "$or", Value: bson.A{
			bson.M{"maxPerUser": bson.M{"$gt": 0}},
			bson.M{"maxPerUser": 0, "defaultedMaxPerUser": true,
				"ticket_type": TicketTypeSeatedAuto, "seatingPlanId": bson.M{"$exists": true, "$ne": ""}},
		}},
		{Key: "$jsonSchema", Value: bson.D{
			{Key: "bsonType", Value: "object"},
			{Key: "required", Value: bson.A{"_id", "title", "price", "userId", "quota", "reserved", "sold", "maxPerUser", "version", "createdAt", "updatedAt"}},
			{Key: "properties", Value: bson.D{
				{Key: "_id", Value: bson.D{{Key: "bsonType", Value: "string"}}},
				{Key: "title", Value: bson.D{
					{Key: "bsonType", Value: "string"},
					{Key: "minLength", Value: 1},
					{Key: "maxLength", Value: 200},
				}},
				{Key: "price", Value: bson.D{
					{Key: "bsonType", Value: "string"},
					{Key: "minLength", Value: 1},
				}},
				{Key: "userId", Value: bson.D{{Key: "bsonType", Value: "string"}}},
				{Key: "quota", Value: bson.D{
					{Key: "bsonType", Value: "int"},
					{Key: "minimum", Value: 1},
				}},
				{Key: "reserved", Value: bson.D{
					{Key: "bsonType", Value: "int"},
					{Key: "minimum", Value: 0},
				}},
				{Key: "sold", Value: bson.D{
					{Key: "bsonType", Value: "int"},
					{Key: "minimum", Value: 0},
				}},
				{Key: "maxPerUser", Value: bson.D{
					{Key: "bsonType", Value: "int"},
					{Key: "minimum", Value: 0},
				}},
				{Key: "version", Value: bson.D{{Key: "bsonType", Value: "int"}}},
				// seatingPlanId is optional — present only for seated tickets.
				{Key: "seatingPlanId", Value: bson.D{{Key: "bsonType", Value: "string"}}},
			}},
		}},
	}
	createOpts := options.CreateCollection().SetValidator(validator)
	err := createCollectionWithRetry(ctx, db, "tickets", createOpts)
	if err != nil {
		var cmdErr mongo.CommandError
		if !errors.As(err, &cmdErr) || cmdErr.Code != 48 {
			return fmt.Errorf("create collection: %w", err)
		}
		// Code 48 = NamespaceExists — collection already exists, apply validator via collMod
		cmd := bson.D{
			{Key: "collMod", Value: "tickets"},
			{Key: "validator", Value: validator},
			{Key: "validationLevel", Value: "strict"},
		}
		if modErr := db.RunCommand(ctx, cmd).Err(); modErr != nil {
			return fmt.Errorf("collMod: %w", modErr)
		}
	}
	return nil
}

// createCollectionWithRetry retries CreateCollection on transient replica-set
// errors (no elected primary, stepdown, repl state change) for up to 10s.
// Real replica-set failovers and Testcontainers cold-starts can briefly leave
// the driver pointed at a non-primary node.
func createCollectionWithRetry(ctx context.Context, db *mongo.Database, name string, opts ...options.Lister[options.CreateCollectionOptions]) error {
	const maxWait = 10 * time.Second
	const step = 200 * time.Millisecond
	deadline := time.Now().Add(maxWait)
	for {
		err := db.CreateCollection(ctx, name, opts...)
		if err == nil || !isTransientPrimaryError(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(step):
		}
	}
}

func isTransientPrimaryError(err error) bool {
	var cmdErr mongo.CommandError
	if !errors.As(err, &cmdErr) {
		return false
	}
	switch cmdErr.Code {
	case 10107, // NotWritablePrimary
		13435, // NotPrimaryNoSecondaryOk
		13436, // NotPrimaryOrSecondary
		189,   // PrimaryStepdown
		11602: // InterruptedDueToReplStateChange
		return true
	}
	return false
}

func ensureReservationCollectionSchema(ctx context.Context, db *mongo.Database, coll *mongo.Collection) error {
	validator := bson.D{
		{Key: "$jsonSchema", Value: bson.D{
			{Key: "bsonType", Value: "object"},
			{Key: "required", Value: bson.A{"_id", "ticketId", "userId", "quantity", "status", "createdAt", "updatedAt"}},
			{Key: "properties", Value: bson.D{
				{Key: "_id", Value: bson.D{{Key: "bsonType", Value: "string"}}},
				{Key: "ticketId", Value: bson.D{{Key: "bsonType", Value: "string"}}},
				{Key: "userId", Value: bson.D{{Key: "bsonType", Value: "string"}}},
				{Key: "quantity", Value: bson.D{
					{Key: "bsonType", Value: "int"},
					{Key: "minimum", Value: 1},
				}},
				{Key: "status", Value: bson.D{
					{Key: "bsonType", Value: "string"},
					{Key: "enum", Value: bson.A{"RESERVED", "RELEASED", "SOLD", "EXPIRED"}},
				}},
			}},
		}},
	}

	createOpts := options.CreateCollection().SetValidator(validator)
	err := createCollectionWithRetry(ctx, db, coll.Name(), createOpts)
	if err != nil {
		var cmdErr mongo.CommandError
		if !errors.As(err, &cmdErr) || cmdErr.Code != 48 {
			return fmt.Errorf("create collection: %w", err)
		}
		// Code 48 = NamespaceExists — collection already exists, apply validator via collMod
		cmd := bson.D{
			{Key: "collMod", Value: coll.Name()},
			{Key: "validator", Value: validator},
			{Key: "validationLevel", Value: "strict"},
		}
		if modErr := db.RunCommand(ctx, cmd).Err(); modErr != nil {
			return fmt.Errorf("collMod: %w", modErr)
		}
	}
	return nil
}

func ensureIndexes(ctx context.Context, coll *mongo.Collection) error {
	_, err := coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "event.starts_at", Value: 1}, {Key: "_id", Value: 1}}, Options: options.Index().SetName("idx_catalog_date")},
		{
			Keys:    bson.D{{Key: "_id", Value: 1}},
			Options: options.Index().SetName("idx_id_asc"),
		},
		{
			Keys:    bson.D{{Key: "userId", Value: 1}},
			Options: options.Index().SetName("idx_userId"),
		},
		{
			Keys:    bson.D{{Key: "orderId", Value: 1}},
			Options: options.Index().SetName("idx_orderId").SetSparse(true),
		},
		// Sparse: only tickets that already belong to an account are indexed, so the
		// index grows as the ownership backfill runs. Mongo 4.2+ builds it without
		// blocking reads or writes.
		{
			Keys:    bson.D{{Key: "accountId", Value: 1}},
			Options: options.Index().SetName("idx_accountId").SetSparse(true),
		},
		// Sparse index for seating plan lookups — only present on seated tickets.
		{
			Keys:    bson.D{{Key: "seatingPlanId", Value: 1}},
			Options: options.Index().SetName("idx_seatingPlanId").SetSparse(true),
		},
		// Lets the reconciler find tickets with unresolved pending holds.
		{
			Keys:    bson.D{{Key: "pendingHolds.at", Value: 1}},
			Options: options.Index().SetName("idx_pendingHolds_at").SetSparse(true),
		},
		// Lets the reconciler find tickets with unsettled pending ends.
		{
			Keys:    bson.D{{Key: "pendingEnds.at", Value: 1}},
			Options: options.Index().SetName("idx_pendingEnds_at").SetSparse(true),
		},
		// Multikey index backing ClaimPendingOutboxEvents. Without it every claim
		// is a COLLSCAN of the whole tickets collection, ~2×/sec per relay replica
		// even when there is nothing to publish.
		//
		// Deliberately NOT a partial index. A partialFilterExpression would keep
		// drained documents out of the index, but MongoDB only uses a partial
		// index when it can prove the query is a subset of the partial filter,
		// and it cannot prove that through an $elemMatch: measured on MongoDB
		// 7.0.14, both {"outbox.0": {$exists: true}} and
		// {"outbox.nextAttemptAt": {$exists: true}} fell back to a COLLSCAN
		// (19 996 docs examined for 1 match). This plain multikey index is
		// selected and examines 1 key / 1 doc for the same query.
		//
		// Drained documents still get a null key here, so index *size* tracks
		// collection size — but $lte on a date is type-bracketed, so the scan
		// never visits those null keys and claim *cost* tracks backlog depth.
		{
			Keys:    bson.D{{Key: "outbox.nextAttemptAt", Value: 1}},
			Options: options.Index().SetName("idx_outbox_pending"),
		},
	})
	return err
}

// audit_log rows are keyed by the outbox event id (_id), which is what makes a
// replayed event write its entry once.
func ensureAuditIndexes(ctx context.Context, coll *mongo.Collection) error {
	_, err := coll.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "resource", Value: 1}, {Key: "at", Value: -1}},
		Options: options.Index().SetName("idx_resource_at"),
	})
	return err
}

// WriteAuditEntry stores an audit entry under the outbox event id. It is
// idempotent: writing the same event id again leaves the first row untouched.
func (r *MongoTicketRepository) WriteAuditEntry(ctx context.Context, eventID string, entry audit.Entry) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if entry.At.IsZero() {
		entry.At = time.Now().UTC()
	}
	_, err := r.auditLog.UpdateOne(ctx,
		bson.M{"_id": eventID},
		bson.M{"$setOnInsert": entry.Redacted()},
		options.UpdateOne().SetUpsert(true),
	)
	if err != nil {
		return fmt.Errorf("write audit entry: %w", err)
	}
	return nil
}

func ensureReservationIndexes(ctx context.Context, coll *mongo.Collection) error {
	_, err := coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
		// Primary lookup by reservationId is handled by the _id index.
		// Composite index for per-ticket and per-user reservation queries.
		{
			Keys:    bson.D{{Key: "ticketId", Value: 1}, {Key: "status", Value: 1}},
			Options: options.Index().SetName("idx_ticketId_status"),
		},
		{
			Keys:    bson.D{{Key: "userId", Value: 1}, {Key: "ticketId", Value: 1}, {Key: "status", Value: 1}},
			Options: options.Index().SetName("idx_userId_ticketId_status"),
		},
		// Sparse index for finalized reservations — orderId is only set post-finalization.
		{
			Keys:    bson.D{{Key: "orderId", Value: 1}},
			Options: options.Index().SetName("idx_orderId_sparse").SetSparse(true),
		},
		// TTL-style index for expiry sweeper — used by the reconciliation worker.
		{
			Keys:    bson.D{{Key: "expiresAt", Value: 1}},
			Options: options.Index().SetName("idx_expiresAt").SetSparse(true),
		},
	})
	return err
}

// Create inserts a new ticket, generating a UUID if ID is empty.
// Quota defaults: Quota=1, Reserved=0, Sold=0, MaxPerUser=1 if not supplied by caller.
func (r *MongoTicketRepository) Create(ctx context.Context, t *Ticket) error {
	if t.ID == "" {
		t.ID = uuid.NewString()
	}
	now := time.Now().UTC()
	t.CreatedAt = now
	t.UpdatedAt = now
	t.Version = 1

	// Apply quota defaults for tickets that don't specify them (backward compat).
	if t.Quota == 0 {
		t.Quota = 1
	}
	if t.MaxPerUser == 0 {
		t.MaxPerUser = 1
	}
	if len(t.PendingOutbox) > 0 {
		for index := range t.PendingOutbox {
			normalizePendingOutboxEvent(t, &t.PendingOutbox[index])
		}
		t.Outbox = append(t.Outbox, t.PendingOutbox...)
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	_, err := r.collection.InsertOne(ctx, t)
	if err != nil {
		return fmt.Errorf("insert ticket: %w", err)
	}

	// Seed Redis availability counter after durable write succeeds.
	// Use force=false so a key that survived a previous create (e.g. retry) is not reset.
	if r.quota != nil {
		available := t.Quota - t.Reserved - t.Sold
		if seedErr := r.quota.Seed(ctx, t.ID, available, false); seedErr != nil {
			// Non-fatal: Redis will be re-seeded by the reconciliation worker.
			// Log here would be ideal; for now return the error so callers are aware.
			return fmt.Errorf("seed redis quota: %w", seedErr)
		}
	}

	return nil
}

// FindByIDUncached reads straight from MongoDB, like FindByID, so callers can
// bypass a caching wrapper around the repository.
func (r *MongoTicketRepository) FindByIDUncached(ctx context.Context, id string) (*Ticket, error) {
	return r.FindByID(ctx, id)
}

// FindByID retrieves a ticket by its UUID string ID.
func (r *MongoTicketRepository) FindByID(ctx context.Context, id string) (*Ticket, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var t Ticket
	err := r.collection.FindOne(ctx, bson.M{"_id": id}).Decode(&t)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, ErrTicketNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("find ticket by id: %w", err)
	}
	return &t, nil
}

// FindByIDs fetches multiple tickets in a single MongoDB $in query and returns
// them in the same order as the input ids slice.  Missing tickets are nil at
// the corresponding position.
func (r *MongoTicketRepository) FindByIDs(ctx context.Context, ids []string) ([]*Ticket, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	cursor, err := r.collection.Find(ctx, bson.M{"_id": bson.M{"$in": ids}})
	if err != nil {
		return nil, fmt.Errorf("find tickets by ids: %w", err)
	}
	defer cursor.Close(ctx) //nolint:errcheck

	byID := make(map[string]*Ticket, len(ids))
	for cursor.Next(ctx) {
		var t Ticket
		if err := cursor.Decode(&t); err != nil {
			return nil, fmt.Errorf("decode ticket: %w", err)
		}
		byID[t.ID] = &t
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("cursor error: %w", err)
	}

	out := make([]*Ticket, len(ids))
	for i, id := range ids {
		out[i] = byID[id] // nil if not found
	}
	return out, nil
}

// maxFindLimit is the most rows FindAll returns: the largest public page (100)
// plus the one extra row callers read to learn whether another page follows.
const maxFindLimit = 101

// FindAll returns a page of tickets ordered by createdAt descending (newest first).
// p.After is a compound cursor "<createdAtUnixMilli>:<id>" from the last ticket seen.
// p.Limit caps results (max 100, default 20).
// Supports filtering by search (title regex), category, price range, and availability.
func (r *MongoTicketRepository) FindAll(ctx context.Context, p PaginationParams) ([]*Ticket, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	limit := p.Limit
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, maxFindLimit)

	filter := bson.M{}
	if p.MatchIDs != nil {
		filter["_id"] = bson.M{"$in": p.MatchIDs}
	}
	if p.After != "" && p.Sort == "" {
		if ms, id, ok := parseCursor(p.After); ok {
			cursorTime := time.UnixMilli(ms).UTC()
			filter = bson.M{"$or": bson.A{
				bson.M{"createdAt": bson.M{"$lt": cursorTime}},
				bson.M{"createdAt": cursorTime, "_id": bson.M{"$lt": id}},
			}}
		}
	}

	if !p.CatalogAt.IsZero() {
		filter["$and"] = bson.A{bson.M{"$or": bson.A{
			bson.M{"event.starts_at": bson.M{"$in": bson.A{nil, noStart}}},
			bson.M{"event.starts_at": bson.M{"$gt": p.CatalogAt.Add(-CatalogGrace)}},
			bson.M{"event.ends_at": bson.M{"$gt": p.CatalogAt}},
		}}}
	}

	// Apply search filter (case-insensitive regex on title).
	if p.Search != "" {
		filter["title"] = bson.M{
			"$regex":   regexp.QuoteMeta(p.Search),
			"$options": "i",
		}
	}

	// Apply category filter.
	if len(p.Categories) > 0 {
		filter["category"] = bson.M{"$in": p.Categories}
	}

	// Apply ticket type filter. General admission is stored as "GA" or not at
	// all, so it is everything that is not seated.
	if p.Seated != nil {
		op := "$nin"
		if *p.Seated {
			op = "$in"
		}
		filter["ticket_type"] = bson.M{op: bson.A{TicketTypeSeatedManual, TicketTypeSeatedAuto}}
	}

	// Collect all $expr conditions to be merged with $and.
	var exprConditions []bson.M

	// Apply availability filter if requested.
	// For GA tickets: sold < quota (has remaining inventory).
	// For SEATED tickets: seatingPlanId must be non-empty (availability managed by venue-service).
	if p.AvailableOnly {
		// An unzoned GA event has no seatingPlanId field at all; comparing the
		// missing field with "" would count it as having a plan.
		plan := bson.M{"$ifNull": bson.A{"$seatingPlanId", ""}}
		exprConditions = append(exprConditions, bson.M{
			"$or": bson.A{
				// GA tickets: must have sold < quota (available inventory)
				bson.M{"$lt": bson.A{"$sold", "$quota"}},
				// SEATED tickets: must have a seatingPlanId (availability managed by venue-service)
				bson.M{"$ne": bson.A{plan, ""}},
			},
		})
	}

	// Linked plans can store zero or an old price after switching to section
	// pricing. The catalog applies the bounds to the live offer for those plans.
	if p.MinPrice != nil || p.MaxPrice != nil {
		both, _ := filter["$and"].(bson.A)
		filter["$and"] = append(both, bson.M{"$or": bson.A{
			bson.M{"seatingPlanId": bson.M{"$nin": bson.A{nil, ""}}},
			priceRange(p.MinPrice, p.MaxPrice),
		}})
	}

	// Merge all $expr conditions with $and.
	if len(exprConditions) > 0 {
		filter["$expr"] = bson.M{"$and": exprConditions}
	}

	if p.Sort != "" {
		return r.sortedTickets(ctx, filter, p, limit)
	}
	opts := options.Find().
		SetSort(bson.D{{Key: "createdAt", Value: -1}, {Key: "_id", Value: -1}}).
		SetLimit(int64(limit))

	cursor, err := r.collection.Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("find all tickets: %w", err)
	}
	defer cursor.Close(ctx) //nolint:errcheck

	var tickets []*Ticket
	if err := cursor.All(ctx, &tickets); err != nil {
		return nil, fmt.Errorf("decode tickets: %w", err)
	}
	return tickets, nil
}

// Update uses optimistic concurrency control (OCC) via the version field.
// It atomically increments version and updates updatedAt.
// Only title, price, quota, maxPerUser, and orderId are mutable via this method;
// reserved and sold counters are managed exclusively by the reservation methods.
func (r *MongoTicketRepository) Update(ctx context.Context, t *Ticket) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	previousVersion := t.Version
	t.Version++
	t.UpdatedAt = time.Now().UTC()
	if len(t.PendingOutbox) > 0 {
		for index := range t.PendingOutbox {
			normalizePendingOutboxEvent(t, &t.PendingOutbox[index])
		}
	}

	filter := bson.M{"_id": t.ID, "version": previousVersion}
	setFields := bson.M{
		"title":         t.Title,
		"price":         t.Price,
		"orderId":       t.OrderID,
		"seatingPlanId": t.SeatingPlanID,
		"ticket_type":   t.TicketType,
		"quota":         t.Quota,
		"maxPerUser":    t.MaxPerUser,
		"version":       t.Version,
		"updatedAt":     t.UpdatedAt,
	}
	if t.Event != nil {
		setFields["event"] = t.Event
	}
	update := bson.M{"$set": setFields}
	if len(t.PendingOutbox) > 0 {
		update["$push"] = bson.M{"outbox": bson.M{"$each": t.PendingOutbox}}
	}

	result, err := r.collection.UpdateOne(ctx, filter, update)
	if err != nil {
		return fmt.Errorf("update ticket: %w", err)
	}
	if result.MatchedCount == 0 {
		// Distinguish not-found from a concurrent version conflict:
		// do a follow-up find to check whether the document exists.
		var existing Ticket
		findErr := r.collection.FindOne(ctx, bson.M{"_id": t.ID}).Decode(&existing)
		if errors.Is(findErr, mongo.ErrNoDocuments) {
			return ErrTicketNotFound
		}
		// Document exists but version did not match — concurrent update detected.
		return ErrVersionConflict
	}
	return nil
}

// Ping checks MongoDB connectivity — used by the readiness health check.
func (r *MongoTicketRepository) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return r.client.Ping(ctx, nil)
}

// Close disconnects the MongoDB client gracefully, but only when this
// repository dialled it. Disconnecting a client owned by the caller would tear
// the pool out from under whatever else is sharing it.
func (r *MongoTicketRepository) Close(ctx context.Context) error {
	if !r.ownsClient {
		return nil
	}
	return r.client.Disconnect(ctx)
}

// ReserveTicket atomically sets orderId on a ticket.
// The filter includes orderId:"" as an OCC guard — if the ticket is already
// reserved (orderId != ""), the update matches nothing and returns ErrTicketReserved.
func (r *MongoTicketRepository) ReserveTicket(ctx context.Context, ticketID, orderID string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// OCC guard: only match tickets that are not yet reserved (orderId is absent or empty string).
	filter := bson.M{
		"_id":     ticketID,
		"orderId": bson.M{"$in": bson.A{"", nil}},
	}
	update := bson.M{
		"$set": bson.M{
			"orderId":   orderID,
			"updatedAt": time.Now().UTC(),
		},
		"$inc": bson.M{"version": 1},
	}

	result, err := r.collection.UpdateOne(ctx, filter, update)
	if err != nil {
		return fmt.Errorf("reserve ticket %s: %w", ticketID, err)
	}
	if result.MatchedCount == 0 {
		// Either the ticket doesn't exist, or it's already reserved — distinguish by FindByID.
		var t Ticket
		findErr := r.collection.FindOne(ctx, bson.M{"_id": ticketID}).Decode(&t)
		if errors.Is(findErr, mongo.ErrNoDocuments) {
			return ErrTicketNotFound
		}
		return ErrTicketReserved
	}
	return nil
}

// ReleaseTicket atomically clears the orderId on a ticket.
// It is idempotent: if orderId is already empty the update is a no-op.
func (r *MongoTicketRepository) ReleaseTicket(ctx context.Context, ticketID string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	filter := bson.M{"_id": ticketID}
	update := bson.M{
		"$unset": bson.M{"orderId": ""},
		"$set":   bson.M{"updatedAt": time.Now().UTC()},
		"$inc":   bson.M{"version": 1},
	}

	result, err := r.collection.UpdateOne(ctx, filter, update)
	if err != nil {
		return fmt.Errorf("release ticket %s: %w", ticketID, err)
	}
	if result.MatchedCount == 0 {
		return ErrTicketNotFound
	}
	return nil
}

// ─── Quota-based reservation methods ─────────────────────────────────────────

// CreateReservation writes a new TicketReservation to MongoDB and atomically
// increments the ticket's reserved counter using a single findOneAndUpdate with
// an $expr guard. No multi-document transaction is used so this works on
// standalone MongoDB instances (including local Docker Compose).
//
// Atomicity guarantee: the ticket counter increment uses a conditional filter
// ($expr: reserved + sold + quantity <= quota) so concurrent over-reservation
// is prevented at the document level. The reservation insert that follows is
// best-effort — if it fails the ticket counter is compensated via a follow-up
// decrement. Redis is used as a fast pre-check gate when available.
//
// Returns ErrTicketNotFound if the ticket does not exist.
// Returns ErrInsufficientQuota if quota - reserved - sold < quantity.
// Returns ErrPerUserLimitExceeded if the per-user cap would be breached.
func (r *MongoTicketRepository) CreateReservation(ctx context.Context, res *TicketReservation) error {
	now := time.Now().UTC()
	if res.CreatedAt.IsZero() {
		res.CreatedAt = now
	}
	res.UpdatedAt = now
	res.Status = ReservationStatusReserved

	// ── Redis hot-path gate ────────────────────────────────────────────────────
	// When Redis is available, reject obvious quota/limit violations before
	// hitting Mongo. This reduces write amplification on sold-out tickets and
	// provides low-latency feedback to callers.
	//
	// If the availability key is not initialised (ErrKeyNotInitialised) we fall
	// through to Mongo — the reservation ledger is authoritative.
	// The attempt's token exists before the Redis step so the Redis entry, the
	// pending hold and the ledger row all carry it.
	holdToken := uuid.NewString()
	res.HoldToken = holdToken
	qh := cache.Hold{Token: holdToken, TicketID: res.TicketID, UserID: res.UserID, ReservationID: res.ID, Quantity: res.Quantity}
	var redisReserved bool
	if r.quota != nil {
		var maxPerUser int
		if t, findErr := r.FindByID(ctx, res.TicketID); findErr == nil {
			maxPerUser = t.MaxPerUser
		}
		// maxPerUser == 0 means the ticket was not found; Mongo will return
		// ErrTicketNotFound below — no need to call Redis.
		if maxPerUser > 0 {
			redisErr := r.quota.Reserve(ctx, qh, maxPerUser, now.Add(DefaultPendingHoldRetryAfter))
			switch {
			case errors.Is(redisErr, cache.ErrKeyNotInitialised):
				// Key absent — fall through to Mongo; do not set redisReserved.
			case errors.Is(redisErr, cache.ErrQuotaInsufficient):
				return ErrInsufficientQuota
			case errors.Is(redisErr, cache.ErrUserLimitExceeded):
				return ErrPerUserLimitExceeded
			case redisErr != nil:
				// The script may have run even though the reply was lost, and may
				// still run later. Remove the entry by token now; if it is applied
				// after this, recovery finds an entry no attempt can commit.
				r.releaseHold(ctx, qh)
				return fmt.Errorf("redis reserve: %w", redisErr)
			default:
				redisReserved = true
			}
		}
	}

	// ── Quota availability + per-user limit check (Mongo reads) ──────────────
	// Read the ticket first to check both available inventory and the per-user cap.
	// Quota insufficiency is checked before the per-user cap so that the most
	// fundamental constraint (not enough inventory) takes precedence when both
	// would fire simultaneously. This is a non-transactional read-then-write;
	// the Redis gate above covers the concurrent case for the hot path.
	ticket, findErr := r.FindByID(ctx, res.TicketID)
	if findErr != nil {
		if redisReserved {
			r.releaseHold(ctx, qh)
		}
		return findErr // ErrTicketNotFound or wrapped error
	}

	// Check overall quota first — if there is not enough inventory this takes
	// precedence over the per-user cap.
	available := ticket.Quota - ticket.Reserved - ticket.Sold
	if available < res.Quantity {
		if redisReserved {
			r.releaseHold(ctx, qh)
		}
		return ErrInsufficientQuota
	}

	userActive, sumErr := r.sumUserActiveReservations(ctx, res.TicketID, res.UserID)
	if sumErr != nil {
		if redisReserved {
			r.releaseHold(ctx, qh)
		}
		return fmt.Errorf("check per-user limit: %w", sumErr)
	}
	if userActive+res.Quantity > ticket.MaxPerUser {
		if redisReserved {
			r.releaseHold(ctx, qh)
		}
		return ErrPerUserLimitExceeded
	}

	// ── Atomic ticket counter increment ───────────────────────────────────────
	// Use findOneAndUpdate with a conditional $expr filter as a single atomic
	// operation. If the filter doesn't match (ticket not found or quota
	// exhausted), we disambiguate with a follow-up read.
	ticketFilter := bson.M{
		"_id": res.TicketID,
		// A plan may have been attached since ReserveQuota checked. GA tickets
		// omit this field on insert or store the empty string on update.
		"seatingPlanId": bson.M{"$in": bson.A{nil, ""}},
		"$expr": bson.M{
			"$lte": bson.A{
				bson.M{"$add": bson.A{"$reserved", "$sold", res.Quantity}},
				"$quota",
			},
		},
	}
	// The same atomic update records a pending hold describing these units. It is
	// removed once the ledger row exists, or settled by compensation/recovery,
	// so the counter increment is never left without an owner.
	hold := newPendingHold(holdToken, res, now)
	ticketUpdate := bson.M{
		"$inc":  bson.M{"reserved": res.Quantity, "version": 1},
		"$set":  bson.M{"updatedAt": now},
		"$push": bson.M{"pendingHolds": hold},
	}
	result, updErr := r.collection.UpdateOne(ctx, ticketFilter, ticketUpdate)
	if updErr != nil {
		if redisReserved {
			if definiteWriteFailure(updErr) {
				// The server rejected the update: nothing was added to `reserved`.
				r.releaseHold(ctx, qh)
			} else {
				// The update may have landed, and its pending entry may already be
				// recovered with availability rebuilt from the counter. Crediting
				// availability here could count the units twice, so only the buyer's
				// count is cleared; the reconciler restores availability.
				r.dropHold(ctx, qh)
			}
		}
		return fmt.Errorf("increment ticket reserved counter: %w", updErr)
	}
	if result.MatchedCount == 0 {
		// The ticket disappeared, became seated, or ran out of quota.
		if redisReserved {
			r.releaseHold(ctx, qh)
		}
		return ErrInsufficientQuota
	}

	// ── Insert reservation document ───────────────────────────────────────────
	// Every step from here is bounded, and runs on a context that a cancelled
	// caller cannot strand, so the pending hold is settled promptly.
	postCtx, postCancel := context.WithTimeout(context.WithoutCancel(ctx), postIncrementTimeout)
	defer postCancel()

	insCtx, insCancel := context.WithTimeout(ctx, postIncrementTimeout)
	_, insErr := r.reservations.InsertOne(insCtx, res)
	insCancel()
	if insErr == nil {
		if _, err := r.settlePendingHold(postCtx, res.TicketID, hold, false); err != nil {
			// Harmless: recovery sees the row carrying our token and only drops the entry.
			r.log.Warn("failed to clear pending hold after reservation insert",
				zap.String("ticketId", res.TicketID), zap.String("reservationId", res.ID), zap.Error(err))
		}
		return nil
	}

	// The insert failed. When the server certainly rejected it, the units go back
	// directly. When the outcome is unknown the row may still land, so the fence
	// in resolvePendingHold decides instead of guessing.
	var settleErr error
	outcome := holdAborted
	settled := false
	var status ReservationStatus
	if definiteWriteFailure(insErr) {
		settled, settleErr = r.settlePendingHold(postCtx, res.TicketID, hold, true)
	} else {
		var resolved holdResolution
		resolved, settleErr = r.resolvePendingHold(postCtx, res.TicketID, hold)
		outcome, status, settled = resolved.Outcome, resolved.Status, resolved.Settled
	}
	if settleErr != nil {
		// The pending hold stays on the ticket and the reconciler settles it;
		// surface it so the drift is visible meanwhile (docs/09).
		r.log.Error("failed to settle pending hold after reservation insert failure",
			zap.String("ticketId", res.TicketID),
			zap.Int("quantity", res.Quantity),
			zap.Error(settleErr))
	}

	switch outcome {
	case holdCommitted:
		// The insert did commit. Whatever has happened to the row since (release,
		// finalize, expiry) already adjusted Mongo and Redis, so nothing is
		// given back here.
		if status == ReservationStatusReserved {
			return nil
		}
		return &ReservationInactiveError{ReservationID: res.ID, Status: status}
	case holdUnknown:
		// The attempt may have committed or still commit: the Redis debit stays,
		// matching the units the ticket still holds. Recovery settles Mongo and
		// the reconciler recomputes availability.
		r.log.Error("reservation insert outcome unknown; Redis quota left debited",
			zap.String("ticketId", res.TicketID),
			zap.String("reservationId", res.ID),
			zap.Int("quantity", res.Quantity))
		return fmt.Errorf("insert reservation: %w", insErr)
	}
	if redisReserved {
		if settled && settleErr == nil {
			// This call moved the units out of `reserved` itself, so it also
			// returns them to Redis availability.
			r.releaseHold(ctx, qh)
		} else {
			// Someone else already settled the entry (availability was rebuilt
			// from the counter since) or settling failed (the counter still
			// holds the units). Either way availability is the reconciler's:
			// only the buyer's entry is removed here.
			r.dropHold(ctx, qh)
		}
	}
	return fmt.Errorf("insert reservation: %w", insErr)
}

// redisCleanupTimeout bounds a Redis clean-up that must run even when the
// caller's context is already cancelled.
const redisCleanupTimeout = 5 * time.Second

// releaseHold removes the attempt's Redis entry and returns its units to
// availability, but only if this call removed the entry. Use it only when this
// attempt itself is the one that gives the units back.
func (r *MongoTicketRepository) releaseHold(ctx context.Context, h cache.Hold) {
	r.removeHold(ctx, h, true)
}

// dropHold removes the attempt's Redis entry and leaves availability to the
// reconciler. Use it whenever someone else may already have moved the units.
func (r *MongoTicketRepository) dropHold(ctx context.Context, h cache.Hold) {
	r.removeHold(ctx, h, false)
}

// removeHold runs on a context a cancelled caller cannot strand. A failure is
// logged and left to recovery, which removes the entry once the ledger shows
// the attempt can no longer commit.
func (r *MongoTicketRepository) removeHold(ctx context.Context, h cache.Hold, credit bool) {
	if r.quota == nil || h.Token == "" {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redisCleanupTimeout)
	defer cancel()
	var err error
	if credit {
		_, err = r.quota.Release(cctx, h)
	} else {
		_, err = r.quota.Finalize(cctx, h)
	}
	if err != nil {
		r.log.Error("failed to remove Redis hold; recovery will settle it",
			zap.String("ticketId", h.TicketID),
			zap.String("userId", h.UserID),
			zap.String("holdToken", h.Token),
			zap.Error(err))
	}
}

// ledgerHold builds the Redis hold a ledger row's units were recorded under.
func ledgerHold(row *TicketReservation) cache.Hold {
	return cache.Hold{Token: row.HoldToken, TicketID: row.TicketID, UserID: row.UserID, ReservationID: row.ID, Quantity: row.Quantity}
}

// sumUserActiveReservations returns the total quantity of RESERVED reservations
// by the given user for the given ticket.
func (r *MongoTicketRepository) sumUserActiveReservations(ctx context.Context, ticketID, userID string) (int, error) {
	filter := bson.M{
		"ticketId": ticketID,
		"userId":   userID,
		"status":   ReservationStatusReserved,
	}

	cursor, err := r.reservations.Find(ctx, filter)
	if err != nil {
		return 0, fmt.Errorf("find user reservations: %w", err)
	}
	defer cursor.Close(ctx) //nolint:errcheck

	var total int
	for cursor.Next(ctx) {
		var item TicketReservation
		if err := cursor.Decode(&item); err != nil {
			return 0, fmt.Errorf("decode reservation: %w", err)
		}
		total += item.Quantity
	}
	return total, cursor.Err()
}

// FindReservationByID returns the reservation for the given reservationId.
func (r *MongoTicketRepository) FindReservationByID(ctx context.Context, reservationID string) (*TicketReservation, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var res TicketReservation
	err := r.reservations.FindOne(ctx, bson.M{"_id": reservationID}).Decode(&res)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, ErrReservationNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("find reservation by id: %w", err)
	}
	return &res, nil
}

// ReleaseReservation transitions a RESERVED reservation to RELEASED and gives
// its units back on the ticket, exactly once; see endReservation for how a lost
// or interrupted counter update is recovered. Idempotent for RELEASED or
// EXPIRED; ErrReservationConflict for SOLD.
func (r *MongoTicketRepository) ReleaseReservation(ctx context.Context, reservationID string) error {
	return r.endReservation(ctx, reservationID, ReservationStatusReleased, "")
}

// FinalizeReservation transitions a RESERVED reservation to SOLD, sets orderId,
// and moves its units from reserved to sold on the ticket, exactly once; see
// endReservation. Idempotent for SOLD; ErrReservationConflict for RELEASED or
// EXPIRED. If the order's passes were already revoked it then returns the places.
func (r *MongoTicketRepository) FinalizeReservation(ctx context.Context, reservationID, orderID string) error {
	if err := r.endReservation(ctx, reservationID, ReservationStatusSold, orderID); err != nil {
		return err
	}
	r.returnAfterSale(ctx, orderID)
	return nil
}

// ─── Reconciliation helpers ────────────────────────────────────────────────────

// SweepExpiredReservations finds all reservations with status=RESERVED whose
// expiresAt is in the past, transitions each to RELEASED via ReleaseReservation
// (which also restores the ticket counter and Redis quota), and returns the
// count of reservations that were expired.
//
// This method is intended for use by the quota reconciliation worker. It is not
// part of the TicketRepository interface — callers take the concrete type.
func (r *MongoTicketRepository) SweepExpiredReservations(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	now := time.Now().UTC()
	filter := bson.M{
		"status":    ReservationStatusReserved,
		"expiresAt": bson.M{"$lt": now},
	}

	cursor, err := r.reservations.Find(ctx, filter)
	if err != nil {
		return 0, fmt.Errorf("sweep expired reservations: find: %w", err)
	}
	defer cursor.Close(ctx) //nolint:errcheck

	var expired []TicketReservation
	if err := cursor.All(ctx, &expired); err != nil {
		return 0, fmt.Errorf("sweep expired reservations: decode: %w", err)
	}

	count := 0
	for _, res := range expired {
		if releaseErr := r.ReleaseReservation(ctx, res.ID); releaseErr != nil {
			// Log-worthy but non-fatal: continue sweeping remaining reservations.
			// The reconciler will log this at its level.
			continue
		}
		count++
	}
	return count, nil
}

// ClaimPendingOutboxEvents claims up to limit pending outbox events for relay.
// It uses a lease token on the embedded outbox item so multiple workers do not
// process the same event concurrently.
func (r *MongoTicketRepository) ClaimPendingOutboxEvents(ctx context.Context, leaseDuration time.Duration, limit int) ([]ClaimedOutboxEvent, error) {
	if limit <= 0 {
		limit = 1
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	now := time.Now().UTC()
	claimed := make([]ClaimedOutboxEvent, 0, limit)

	for len(claimed) < limit {
		claimToken := uuid.NewString()
		leaseUntil := now.Add(leaseDuration)

		filter := bson.M{
			"outbox": bson.M{"$elemMatch": bson.M{
				"nextAttemptAt": bson.M{"$lte": now},
				"$or": bson.A{
					bson.M{"claimToken": bson.M{"$exists": false}},
					bson.M{"leaseUntil": bson.M{"$lt": now}},
				},
			}},
		}
		update := bson.M{"$set": bson.M{
			"outbox.$.claimToken": claimToken,
			"outbox.$.leaseUntil": leaseUntil,
		}}

		var ticket Ticket
		err := r.collection.FindOneAndUpdate(
			ctx,
			filter,
			update,
			options.FindOneAndUpdate().SetReturnDocument(options.After),
		).Decode(&ticket)
		if errors.Is(err, mongo.ErrNoDocuments) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("claim outbox event: %w", err)
		}

		matched := false
		for _, event := range ticket.Outbox {
			if event.ClaimToken == claimToken {
				claimed = append(claimed, ClaimedOutboxEvent{TicketID: ticket.ID, Event: event})
				matched = true
				break
			}
		}
		if !matched {
			return nil, fmt.Errorf("claim outbox event: claim token %s not found", claimToken)
		}
	}

	return claimed, nil
}

// AcknowledgeOutboxEvent removes a delivered outbox event from the ticket document.
func (r *MongoTicketRepository) AcknowledgeOutboxEvent(ctx context.Context, ticketID, eventID, claimToken string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	filter := bson.M{
		"_id": ticketID,
		"outbox": bson.M{"$elemMatch": bson.M{
			"id":         eventID,
			"claimToken": claimToken,
		}},
	}
	update := bson.M{"$pull": bson.M{"outbox": bson.M{"id": eventID}}}

	result, err := r.collection.UpdateOne(ctx, filter, update)
	if err != nil {
		return fmt.Errorf("ack outbox event: %w", err)
	}
	if result.MatchedCount == 0 {
		return fmt.Errorf("ack outbox event: event %s not claimed", eventID)
	}
	return nil
}

// RequeueOutboxEvent clears a claim and schedules the event for a later retry.
func (r *MongoTicketRepository) RequeueOutboxEvent(ctx context.Context, ticketID, eventID, claimToken, lastErr string, attempts int, nextAttemptAt time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	filter := bson.M{
		"_id": ticketID,
		"outbox": bson.M{"$elemMatch": bson.M{
			"id":         eventID,
			"claimToken": claimToken,
		}},
	}
	update := bson.M{
		"$set": bson.M{
			"outbox.$.attempts":      attempts,
			"outbox.$.lastError":     lastErr,
			"outbox.$.nextAttemptAt": nextAttemptAt,
		},
		"$unset": bson.M{
			"outbox.$.claimToken": "",
			"outbox.$.leaseUntil": "",
		},
	}

	result, err := r.collection.UpdateOne(ctx, filter, update)
	if err != nil {
		return fmt.Errorf("requeue outbox event: %w", err)
	}
	if result.MatchedCount == 0 {
		return fmt.Errorf("requeue outbox event: event %s not claimed", eventID)
	}
	return nil
}
