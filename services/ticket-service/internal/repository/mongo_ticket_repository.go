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
	if idx < 1 {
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
	ID        string            `bson:"_id"` // reservationId (UUID, caller-generated)
	TicketID  string            `bson:"ticketId"`
	OrderID   string            `bson:"orderId,omitempty"` // populated on FinalizeReservation
	UserID    string            `bson:"userId"`
	Quantity  int               `bson:"quantity"`
	Status    ReservationStatus `bson:"status"`
	ExpiresAt *time.Time        `bson:"expiresAt,omitempty"` // nil means no expiry
	CreatedAt time.Time         `bson:"createdAt"`
	UpdatedAt time.Time         `bson:"updatedAt"`
	// AttemptID is a random token written with each insert. When an insert's
	// outcome is unknown it is the only proof that a document with this ID was
	// written by this attempt and not by an earlier request that reused the ID.
	AttemptID string `bson:"attemptId,omitempty"`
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

// PaginationParams controls cursor-based pagination for FindAll.
// After is an opaque compound cursor of the form "<createdAtUnixMilli>:<id>"
// representing the last ticket seen on the previous page (newest-first order).
// Limit is the maximum number of tickets to return (capped at 100; 0 means 20).
// AvailableOnly filters to show only available tickets: GA tickets with sold < quota,
// and SEATED tickets that are not fully booked.
// Search applies case-insensitive regex match on the title field.
// Category filters by the event category enum value.
// MinPrice and MaxPrice filter by price range in whole dollars.
type PaginationParams struct {
	After         string   // compound cursor "<unixMilli>:<id>"; empty = start from beginning
	Limit         int      // max results per page
	AvailableOnly bool     // if true, filter out sold-out tickets
	Search        string   // case-insensitive title search
	Category      string   // event category filter
	MinPrice      *float64 // minimum price in dollars
	MaxPrice      *float64 // maximum price in dollars
}

// TicketRepository defines the storage interface.
type TicketRepository interface {
	Create(ctx context.Context, t *Ticket) error
	FindByID(ctx context.Context, id string) (*Ticket, error)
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

// SnapshotReserver is implemented by repositories whose reservation path reads
// the authoritative ticket itself. ReserveWithTicket behaves like
// CreateReservation but also returns that request-local snapshot and runs
// precheck on it before any write, so callers need no separate (possibly cached)
// lookup to validate or describe the ticket.
type SnapshotReserver interface {
	ReserveWithTicket(ctx context.Context, res *TicketReservation, precheck func(*Ticket) error) (*Ticket, error)
}

// MongoTicketRepository implements TicketRepository against MongoDB.
type MongoTicketRepository struct {
	client       *mongo.Client
	collection   *mongo.Collection
	reservations *mongo.Collection
	auditLog     *mongo.Collection
	quota        cache.QuotaManager // optional; nil means no Redis quota gate
	log          *zap.Logger        // never nil; defaults to a no-op logger
	ownsClient   bool               // true when this repository dialled the client and may disconnect it
}

// Option is a functional option for NewMongoTicketRepository.
type Option func(*MongoTicketRepository)

// WithQuotaManager attaches a Redis QuotaManager to the repository.
// When set, CreateReservation / ReleaseReservation / FinalizeReservation use
// Redis Lua scripts as the hot-path gate; Mongo remains the source of truth.
func WithQuotaManager(qm cache.QuotaManager) Option {
	return func(r *MongoTicketRepository) { r.quota = qm }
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

	repo := &MongoTicketRepository{
		client:       client,
		collection:   coll,
		reservations: resvColl,
		auditLog:     auditColl,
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
					{Key: "minimum", Value: 1},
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

// FindAll returns a page of tickets ordered by createdAt descending (newest first).
// p.After is a compound cursor "<createdAtUnixMilli>:<id>" from the last ticket seen.
// p.Limit caps results (max 100, default 20).
// Supports filtering by search (title regex), category, price range, and availability.
func (r *MongoTicketRepository) FindAll(ctx context.Context, p PaginationParams) ([]*Ticket, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	limit := p.Limit
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	filter := bson.M{}
	if p.After != "" {
		if ms, id, ok := parseCursor(p.After); ok {
			cursorTime := time.UnixMilli(ms).UTC()
			filter = bson.M{"$or": bson.A{
				bson.M{"createdAt": bson.M{"$lt": cursorTime}},
				bson.M{"createdAt": cursorTime, "_id": bson.M{"$lt": id}},
			}}
		}
	}

	// Apply search filter (case-insensitive regex on title).
	if p.Search != "" {
		filter["title"] = bson.M{
			"$regex":   regexp.QuoteMeta(p.Search),
			"$options": "i",
		}
	}

	// Apply category filter.
	if p.Category != "" {
		filter["category"] = p.Category
	}

	// Collect all $expr conditions to be merged with $and.
	var exprConditions []bson.M

	// Apply availability filter if requested.
	// For GA tickets: sold < quota (has remaining inventory).
	// For SEATED tickets: seatingPlanId must be non-empty (availability managed by venue-service).
	if p.AvailableOnly {
		exprConditions = append(exprConditions, bson.M{
			"$or": bson.A{
				// GA tickets: must have sold < quota (available inventory)
				bson.M{"$lt": bson.A{"$sold", "$quota"}},
				// SEATED tickets: must have a seatingPlanId (availability managed by venue-service)
				bson.M{"$ne": bson.A{"$seatingPlanId", ""}},
			},
		})
	}

	// Apply price range filters via $toDouble conversion on the decimal price string.
	if p.MinPrice != nil {
		exprConditions = append(exprConditions, bson.M{
			"$gte": bson.A{
				bson.M{"$toDouble": "$price"},
				*p.MinPrice,
			},
		})
	}
	if p.MaxPrice != nil {
		exprConditions = append(exprConditions, bson.M{
			"$lte": bson.A{
				bson.M{"$toDouble": "$price"},
				*p.MaxPrice,
			},
		})
	}

	// Merge all $expr conditions with $and.
	if len(exprConditions) > 0 {
		filter["$expr"] = bson.M{"$and": exprConditions}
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
	_, err := r.reserve(ctx, res, nil, true)
	return err
}

// maxCapRevalidations bounds how often one reservation re-reads the ticket after
// the per-user cap changed underneath it. Each retry follows a cap edit by an
// operator, so one is already unusual; the bound only stops a pathological flip
// loop from spinning.
const maxCapRevalidations = 2

// cleanupTimeout bounds the cleanup of state this request created (a Redis hold
// or a counter increment) when the request context may already be cancelled.
const cleanupTimeout = 5 * time.Second

// ReserveWithTicket is CreateReservation that also hands back the ticket
// snapshot the decision was made on, and runs precheck on that snapshot before
// any Redis or Mongo write. The snapshot is read from MongoDB for this request
// (never from a cache) so callers can answer from it without a second lookup.
// A non-nil ticket is returned with every error raised after the read; precheck
// errors are returned unchanged. A failed first read is returned as is, before
// Redis is touched.
//
// The guarded counter update also requires the per-user cap to be the one the
// Redis gate and the per-user count were evaluated against. If an operator
// changed the cap in between, the ticket is re-read and the reservation is
// revalidated (at most maxCapRevalidations times, precheck included):
//   - cap raised: the Redis hold taken for this request stays valid and is kept,
//     so a request never debits Redis twice;
//   - cap lowered (or removed): the hold is released and the gate is run again
//     against the new cap, but only once the release is confirmed.
//
// Every Redis release and counter rollback runs on a bounded context detached
// from the request's cancellation, and is never retried: a failed release is
// returned as an error (it is not an inventory answer) and logged, because the
// outcome is unknown and a second debit on top of it could strand stock.
func (r *MongoTicketRepository) ReserveWithTicket(ctx context.Context, res *TicketReservation, precheck func(*Ticket) error) (*Ticket, error) {
	return r.reserve(ctx, res, precheck, false)
}

// reserve implements ReserveWithTicket. With tolerateReadFailure (the
// CreateReservation entry point) a transient failure of the first read with
// Redis configured skips the gate and retries the read once; Mongo's guarded
// update still enforces quota.
func (r *MongoTicketRepository) reserve(ctx context.Context, res *TicketReservation, precheck func(*Ticket) error, tolerateReadFailure bool) (*Ticket, error) {
	now := time.Now().UTC()
	if res.CreatedAt.IsZero() {
		res.CreatedAt = now
	}
	res.UpdatedAt = now
	res.Status = ReservationStatusReserved
	res.AttemptID = newAttemptID()

	ticket, findErr := r.FindByID(ctx, res.TicketID)
	skipRedis := false
	if findErr != nil && tolerateReadFailure && r.quota != nil && !errors.Is(findErr, ErrTicketNotFound) && ctx.Err() == nil {
		skipRedis = true
		ticket, findErr = r.FindByID(ctx, res.TicketID)
	}
	if findErr != nil {
		return nil, findErr // ErrTicketNotFound or wrapped error
	}
	if precheck != nil {
		if err := precheck(ticket); err != nil {
			return ticket, err
		}
	}

	var redisReserved bool
	// releaseRedis undoes this request's Redis hold, once, on a bounded context.
	// On failure the hold's state is unknown: it is logged and returned, and the
	// caller must stop instead of debiting again.
	releaseRedis := func() error {
		if !redisReserved {
			return nil
		}
		cctx, cancel := cleanupContext(ctx)
		defer cancel()
		if err := r.quota.Release(cctx, res.TicketID, res.UserID, res.Quantity); err != nil {
			r.log.Error("failed to release Redis quota hold; availability and per-user balance need reconciliation",
				zap.String("ticketId", res.TicketID),
				zap.String("userId", res.UserID),
				zap.Int("quantity", res.Quantity),
				zap.Error(err))
			return fmt.Errorf("release redis hold: %w", err)
		}
		redisReserved = false
		return nil
	}
	// abort releases the hold and returns cause with the ticket. If the release
	// fails, that failure is returned instead (cause is only named in the text so
	// callers do not map it to a clean inventory or cap answer).
	abort := func(t *Ticket, cause error) (*Ticket, error) {
		if relErr := releaseRedis(); relErr != nil {
			return t, fmt.Errorf("%w (while handling: %v)", relErr, cause)
		}
		return t, cause
	}

	for revalidations := 0; ; revalidations++ {
		// ── Redis hot-path gate ────────────────────────────────────────────────
		// Reject obvious quota/limit violations before writing to Mongo. If the
		// availability key is not initialised (ErrKeyNotInitialised) we fall
		// through to Mongo — the reservation ledger is authoritative. A hold kept
		// from an earlier pass is not debited again.
		if r.quota != nil && !skipRedis && !redisReserved && ticket.MaxPerUser > 0 {
			redisErr := r.quota.Reserve(ctx, res.TicketID, res.UserID, res.Quantity, ticket.MaxPerUser)
			switch {
			case errors.Is(redisErr, cache.ErrKeyNotInitialised):
				// Key absent — fall through to Mongo; do not set redisReserved.
			case errors.Is(redisErr, cache.ErrQuotaInsufficient):
				return ticket, ErrInsufficientQuota
			case errors.Is(redisErr, cache.ErrUserLimitExceeded):
				return ticket, ErrPerUserLimitExceeded
			case redisErr != nil:
				return ticket, fmt.Errorf("redis reserve: %w", redisErr)
			default:
				redisReserved = true
			}
		}

		// Check overall quota first — if there is not enough inventory this takes
		// precedence over the per-user cap, and the per-user lookup is skipped.
		if ticket.Quota-ticket.Reserved-ticket.Sold < res.Quantity {
			return abort(ticket, ErrInsufficientQuota)
		}

		userActive, sumErr := r.sumUserActiveReservations(ctx, res.TicketID, res.UserID)
		if sumErr != nil {
			return abort(ticket, fmt.Errorf("check per-user limit: %w", sumErr))
		}
		if userActive+res.Quantity > ticket.MaxPerUser {
			return abort(ticket, ErrPerUserLimitExceeded)
		}

		// ── Atomic ticket counter increment ────────────────────────────────────
		// A single conditional update is the atomic step: inventory must still
		// fit and the per-user cap must still be the one validated above (a
		// missing field counts as 0, matching how the ticket was decoded). If the
		// filter doesn't match, a follow-up read tells the causes apart.
		ticketFilter := bson.M{
			"_id": res.TicketID,
			"$expr": bson.M{"$and": bson.A{
				bson.M{"$lte": bson.A{
					bson.M{"$add": bson.A{"$reserved", "$sold", res.Quantity}},
					"$quota",
				}},
				bson.M{"$eq": bson.A{bson.M{"$ifNull": bson.A{"$maxPerUser", 0}}, ticket.MaxPerUser}},
			}},
		}
		ticketUpdate := bson.M{
			"$inc": bson.M{"reserved": res.Quantity, "version": 1},
			"$set": bson.M{"updatedAt": now},
		}
		result, updErr := r.collection.UpdateOne(ctx, ticketFilter, ticketUpdate)
		if updErr != nil {
			// The Mongo counter is the authority and the reconciler re-derives
			// Redis from it, so the hold is released even if this write's outcome
			// is unknown.
			return abort(ticket, fmt.Errorf("increment ticket reserved counter: %w", updErr))
		}
		if result.MatchedCount > 0 {
			break
		}

		// Filter did not match — the ticket disappeared, inventory is exhausted,
		// or the cap changed.
		fresh, readErr := r.FindByID(ctx, res.TicketID)
		if readErr != nil {
			if errors.Is(readErr, ErrTicketNotFound) {
				return abort(ticket, ErrInsufficientQuota)
			}
			return abort(ticket, fmt.Errorf("revalidate ticket: %w", readErr))
		}
		if fresh.MaxPerUser == ticket.MaxPerUser {
			return abort(fresh, ErrInsufficientQuota)
		}
		if revalidations >= maxCapRevalidations {
			return abort(fresh, fmt.Errorf("per-user cap kept changing during reservation of ticket %s", res.TicketID))
		}
		if precheck != nil {
			if err := precheck(fresh); err != nil {
				return abort(fresh, err)
			}
		}
		if fresh.MaxPerUser < ticket.MaxPerUser {
			// The hold was taken under a looser cap and may now exceed it: give it
			// back and gate again, but only after the release is confirmed.
			if relErr := releaseRedis(); relErr != nil {
				return fresh, relErr
			}
		}
		ticket = fresh
	}

	// ── Insert reservation document ───────────────────────────────────────────
	// The ticket counter is already incremented, so the attempt is unwound if the
	// insert did not happen, and kept if it did.
	if _, insErr := r.reservations.InsertOne(ctx, res); insErr != nil {
		// unwind undoes exactly this attempt: the counter increment and the Redis
		// hold. It needs no read, so it works while the store is unhealthy.
		unwind := func() (*Ticket, error) {
			cctx, cancel := cleanupContext(ctx)
			defer cancel()
			compensateUpdate := bson.M{
				"$inc": bson.M{"reserved": -res.Quantity, "version": 1},
				"$set": bson.M{"updatedAt": time.Now().UTC()},
			}
			if _, compErr := r.collection.UpdateOne(cctx, bson.M{"_id": res.TicketID}, compensateUpdate); compErr != nil {
				// The counter rollback failed: `reserved` is now inflated and will
				// undersell this ticket until reconciled. Surface loudly — a silent
				// failure here drifts inventory with no signal (docs/09).
				r.log.Error("failed to compensate ticket reserved counter after reservation insert failure",
					zap.String("ticketId", res.TicketID),
					zap.Int("quantity", res.Quantity),
					zap.Error(compErr))
			}
			_ = releaseRedis() // failure is logged inside
			return ticket, fmt.Errorf("insert reservation: %w", insErr)
		}

		// The server answered that the document was not written (duplicate ID, or
		// any rejected command): nothing to verify.
		if mongo.IsDuplicateKeyError(insErr) || definiteInsertRejection(insErr) {
			return unwind()
		}

		// Unknown outcome (timeout, cancellation, lost reply, write-concern
		// error): the document may or may not have been written.
		switch r.resolveInsert(ctx, res) {
		case insertCommitted:
			if ctx.Err() == nil {
				return ticket, nil
			}
			// The caller is gone, so nobody will use this hold: give it back
			// through the normal release path (the row ends up RELEASED).
			cctx, cancel := cleanupContext(ctx)
			defer cancel()
			if relErr := r.ReleaseReservation(cctx, res.ID); relErr != nil {
				r.log.Error("failed to release a committed reservation abandoned by its caller; counters need reconciliation",
					zap.String("ticketId", res.TicketID),
					zap.String("reservationId", res.ID),
					zap.Int("quantity", res.Quantity),
					zap.Error(relErr))
				return ticket, fmt.Errorf("release abandoned reservation: %w", relErr)
			}
			return ticket, fmt.Errorf("insert reservation: %w", insErr)
		case insertNotWritten:
			return unwind()
		default:
			r.log.Error("reservation insert outcome could not be determined; ticket counter and Redis hold left in place and need reconciliation against the ledger",
				zap.String("ticketId", res.TicketID),
				zap.String("reservationId", res.ID),
				zap.Int("quantity", res.Quantity),
				zap.Error(insErr))
			return ticket, fmt.Errorf("insert reservation: outcome unknown: %w", insErr)
		}
	}

	return ticket, nil
}

type insertOutcome int

const (
	insertUnknown    insertOutcome = iota
	insertCommitted                // a document written by this attempt exists
	insertNotWritten               // this attempt's document does not exist and cannot appear later
)

const resolveInsertTries = 3

// resolveInsert settles an insert whose outcome is unknown by inserting the very
// same document again (same _id, same attempt token), on a context that outlives
// the request. Exactly one of two things then holds:
//   - it succeeds, or it fails as a duplicate of a document carrying this
//     attempt's token: the document written by this attempt exists (the earlier
//     send may land or not; it can only hit a duplicate), so the answer is
//     committed;
//   - it fails as a duplicate of a document with another token: an earlier
//     request owns the ID, this attempt wrote nothing and never will.
//
// Anything else is retried a bounded number of times and then reported as
// unknown. A matching older row is never taken as proof.
func (r *MongoTicketRepository) resolveInsert(ctx context.Context, res *TicketReservation) insertOutcome {
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	for try := 1; try <= resolveInsertTries; try++ {
		_, err := r.reservations.InsertOne(cctx, res)
		if err == nil {
			return insertCommitted
		}
		if mongo.IsDuplicateKeyError(err) {
			existing, findErr := r.FindReservationByID(cctx, res.ID)
			if findErr == nil {
				if existing.AttemptID == res.AttemptID {
					return insertCommitted
				}
				return insertNotWritten
			}
			err = findErr
		}
		r.log.Warn("could not settle reservation insert",
			zap.String("reservationId", res.ID), zap.Int("try", try), zap.Error(err))
		select {
		case <-cctx.Done():
			return insertUnknown
		case <-time.After(time.Duration(try) * 50 * time.Millisecond):
		}
	}
	return insertUnknown
}

// definiteInsertRejection reports whether err proves the server did not write the
// document: it answered with an error for the command or a write error and no
// write-concern error. Timeouts, cancellations, network errors and
// write-concern errors prove nothing.
func definiteInsertRejection(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		mongo.IsTimeout(err) || mongo.IsNetworkError(err) {
		return false
	}
	var we mongo.WriteException
	if errors.As(err, &we) {
		return we.WriteConcernError == nil && len(we.WriteErrors) > 0
	}
	var ce mongo.CommandError
	if errors.As(err, &ce) {
		return !ce.IsMaxTimeMSExpiredError()
	}
	return false
}

func newAttemptID() string { return uuid.NewString() }

// cleanupContext returns a bounded context for cleanup that must still run when
// the request's own context is cancelled or past its deadline. It keeps the
// request's values (trace IDs).
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// sumUserActiveReservations returns the total quantity of RESERVED reservations
// by the given user for the given ticket. The match is scoped to the ticket and
// user, so it uses idx_userId_ticketId_status and returns a single document.
func (r *MongoTicketRepository) sumUserActiveReservations(ctx context.Context, ticketID, userID string) (int, error) {
	pipeline := mongo.Pipeline{
		{{Key: "$match", Value: bson.M{"ticketId": ticketID, "userId": userID, "status": ReservationStatusReserved}}},
		{{Key: "$group", Value: bson.M{"_id": nil, "total": bson.M{"$sum": "$quantity"}}}},
	}
	cursor, err := r.reservations.Aggregate(ctx, pipeline)
	if err != nil {
		return 0, fmt.Errorf("sum user reservations: %w", err)
	}
	defer cursor.Close(ctx) //nolint:errcheck

	var out []struct {
		Total int `bson:"total"`
	}
	if err := cursor.All(ctx, &out); err != nil {
		return 0, fmt.Errorf("decode user reservation total: %w", err)
	}
	if len(out) == 0 {
		return 0, nil
	}
	return out[0].Total, nil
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

// ReleaseReservation transitions a RESERVED reservation to RELEASED and
// decrements the ticket's reserved counter. Uses atomic findOneAndUpdate on the
// reservation document (status filter: RESERVED→RELEASED) to guard against
// concurrent releases; no multi-document transaction is required.
// Idempotent for RELEASED or EXPIRED.
func (r *MongoTicketRepository) ReleaseReservation(ctx context.Context, reservationID string) error {
	now := time.Now().UTC()

	// Atomically transition the reservation from RESERVED to RELEASED.
	// The filter on status:"RESERVED" means only one concurrent caller succeeds;
	// the other sees MatchedCount==0 and treats it as an idempotent no-op.
	resvFilter := bson.M{"_id": reservationID, "status": ReservationStatusReserved}
	resvUpdate := bson.M{"$set": bson.M{"status": ReservationStatusReleased, "updatedAt": now}}
	opts := options.FindOneAndUpdate().SetReturnDocument(options.After)

	var updated TicketReservation
	err := r.reservations.FindOneAndUpdate(ctx, resvFilter, resvUpdate, opts).Decode(&updated)
	if errors.Is(err, mongo.ErrNoDocuments) {
		// Either the reservation does not exist, or it is not in RESERVED state.
		// Check what state it is actually in to give the right error.
		res, findErr := r.FindReservationByID(ctx, reservationID)
		if errors.Is(findErr, ErrReservationNotFound) {
			return ErrReservationNotFound
		}
		if findErr != nil {
			return findErr
		}
		switch res.Status {
		case ReservationStatusReleased, ReservationStatusExpired:
			return nil // already released — idempotent no-op
		case ReservationStatusSold:
			return ErrReservationConflict
		}
		return nil // should not reach here
	}
	if err != nil {
		return fmt.Errorf("update reservation to RELEASED: %w", err)
	}

	// The reservation was successfully transitioned. Now decrement the ticket counter.
	ticketUpdate := bson.M{
		"$inc": bson.M{"reserved": -updated.Quantity, "version": 1},
		"$set": bson.M{"updatedAt": now},
	}
	if _, updErr := r.collection.UpdateOne(ctx, bson.M{"_id": updated.TicketID}, ticketUpdate); updErr != nil {
		return fmt.Errorf("decrement ticket reserved counter on release: %w", updErr)
	}

	// Restore the Redis availability counter after successful Mongo release.
	if r.quota != nil {
		_ = r.quota.Release(ctx, updated.TicketID, updated.UserID, updated.Quantity)
	}

	return nil
}

// FinalizeReservation transitions a RESERVED reservation to SOLD, sets orderId,
// and moves quantity from reserved to sold on the ticket. Uses atomic
// findOneAndUpdate on the reservation document (status filter: RESERVED→SOLD)
// to guard against concurrent finalization; no multi-document transaction is
// required. Idempotent for SOLD.
func (r *MongoTicketRepository) FinalizeReservation(ctx context.Context, reservationID, orderID string) error {
	now := time.Now().UTC()

	// Atomically transition the reservation from RESERVED to SOLD.
	resvFilter := bson.M{"_id": reservationID, "status": ReservationStatusReserved}
	resvUpdate := bson.M{
		"$set": bson.M{
			"status":    ReservationStatusSold,
			"orderId":   orderID,
			"updatedAt": now,
		},
	}
	opts := options.FindOneAndUpdate().SetReturnDocument(options.After)

	var updated TicketReservation
	err := r.reservations.FindOneAndUpdate(ctx, resvFilter, resvUpdate, opts).Decode(&updated)
	if errors.Is(err, mongo.ErrNoDocuments) {
		// Either the reservation does not exist, or it is not in RESERVED state.
		res, findErr := r.FindReservationByID(ctx, reservationID)
		if errors.Is(findErr, ErrReservationNotFound) {
			return ErrReservationNotFound
		}
		if findErr != nil {
			return findErr
		}
		switch res.Status {
		case ReservationStatusSold:
			return nil // already finalized — idempotent no-op
		case ReservationStatusReleased, ReservationStatusExpired:
			return ErrReservationConflict
		}
		return nil // should not reach here
	}
	if err != nil {
		return fmt.Errorf("update reservation to SOLD: %w", err)
	}

	// Move quantity from reserved to sold on the ticket document.
	ticketUpdate := bson.M{
		"$inc": bson.M{"reserved": -updated.Quantity, "sold": updated.Quantity, "version": 1},
		"$set": bson.M{"updatedAt": now},
	}
	if _, updErr := r.collection.UpdateOne(ctx, bson.M{"_id": updated.TicketID}, ticketUpdate); updErr != nil {
		return fmt.Errorf("update ticket counters on finalize: %w", updErr)
	}

	// Clear the per-user reserved counter in Redis. Availability is NOT restored —
	// the quantity was permanently sold.
	if r.quota != nil {
		_ = r.quota.Finalize(ctx, updated.TicketID, updated.UserID, updated.Quantity)
	}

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
