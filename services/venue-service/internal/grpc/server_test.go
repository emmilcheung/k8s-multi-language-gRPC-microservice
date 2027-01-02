package grpcserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	grpcserver "github.com/acme/venue-service/internal/grpc"
	"github.com/acme/venue-service/internal/repository"
	ticketsv1 "github.com/org/ticketing/libs/grpc-stubs/go/tickets/v1"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ── stub repositories ─────────────────────────────────────────────────────────

// stubReservationRepo is a configurable in-memory stub for ReservationRepository.
type stubReservationRepo struct {
	findByIDFn          func(ctx context.Context, id string) (*repository.SeatReservation, error)
	atomicReserveAndFn  func(ctx context.Context, seatIDs []string, r *repository.SeatReservation, ticketBasePrice string) error
	releaseReservFn     func(ctx context.Context, reservationID, reason string) error
	finalizeReservFn    func(ctx context.Context, reservationID, orderID string) error
	createReservationFn func(ctx context.Context, r *repository.SeatReservation) error
	// freeSeats is what AutoAssignAndCreate offers its chooser.
	freeSeats []*repository.Seat
}

// AutoAssignAndCreate runs the chooser over freeSeats and shares
// atomicReserveAndFn for the outcome of the reserve itself.
func (s *stubReservationRepo) AutoAssignAndCreate(ctx context.Context, r *repository.SeatReservation, ticketBasePrice string, maxPerUser int, choose repository.SeatChooser) error {
	var seatIDs []string
	if s.freeSeats != nil {
		var err error
		if seatIDs, err = choose(s.freeSeats); err != nil {
			return err
		}
	}
	return s.AtomicReserveAndCreate(ctx, seatIDs, r, ticketBasePrice, maxPerUser)
}

func (s *stubReservationRepo) FindReservationByID(ctx context.Context, id string) (*repository.SeatReservation, error) {
	if s.findByIDFn != nil {
		return s.findByIDFn(ctx, id)
	}
	return nil, repository.ErrReservationNotFound
}

func (s *stubReservationRepo) AtomicReserveAndCreate(ctx context.Context, seatIDs []string, r *repository.SeatReservation, ticketBasePrice string, maxPerUser int) error {
	if s.atomicReserveAndFn != nil {
		return s.atomicReserveAndFn(ctx, seatIDs, r, ticketBasePrice)
	}
	return nil
}

func (s *stubReservationRepo) ReleaseReservation(ctx context.Context, reservationID, reason string) error {
	if s.releaseReservFn != nil {
		return s.releaseReservFn(ctx, reservationID, reason)
	}
	return nil
}

func (s *stubReservationRepo) FinalizeReservation(ctx context.Context, reservationID, orderID string) error {
	if s.finalizeReservFn != nil {
		return s.finalizeReservFn(ctx, reservationID, orderID)
	}
	return nil
}

func (s *stubReservationRepo) ReturnOrderPlaces(context.Context, repository.PassRevocation, repository.SeatMirror) (repository.ReturnOutcome, error) {
	return repository.ReturnPending, nil
}

func (s *stubReservationRepo) FinishOrderReturns(context.Context, time.Duration, repository.SeatMirror) error {
	return nil
}

func (s *stubReservationRepo) CreateReservation(ctx context.Context, r *repository.SeatReservation) error {
	if s.createReservationFn != nil {
		return s.createReservationFn(ctx, r)
	}
	return nil
}

// nopSectionRepo satisfies SectionRepository with no-ops (not used by the reservation RPCs).
type nopSectionRepo struct {
	getAvailableFn func(ctx context.Context, sectionID string) ([]*repository.Seat, error)
}

func (n *nopSectionRepo) CreateSection(ctx context.Context, s *repository.Section) error {
	return nil
}
func (n *nopSectionRepo) FindSectionByID(ctx context.Context, id string) (*repository.Section, error) {
	return nil, repository.ErrSectionNotFound
}
func (n *nopSectionRepo) ListSectionsByPlan(ctx context.Context, planID string) ([]*repository.Section, error) {
	return nil, nil
}
func (n *nopSectionRepo) UpsertSeat(ctx context.Context, seat *repository.Seat) error { return nil }
func (n *nopSectionRepo) BulkInsertSeats(ctx context.Context, sectionID, planID, sectionType, priceTierID string, rowCount, columnCount int) error {
	return nil
}
func (n *nopSectionRepo) ProvisionFromVenue(_ context.Context, _, _ string) (int, error) {
	return 0, nil
}
func (n *nopSectionRepo) FindSeatsBySection(ctx context.Context, sectionID string) ([]*repository.Seat, error) {
	return nil, nil
}
func (n *nopSectionRepo) FindSeatsByIDs(ctx context.Context, seatIDs []string) ([]*repository.Seat, error) {
	return nil, nil
}
func (n *nopSectionRepo) GetAvailableSeatsInSection(ctx context.Context, sectionID string) ([]*repository.Seat, error) {
	if n.getAvailableFn != nil {
		return n.getAvailableFn(ctx, sectionID)
	}
	return nil, nil
}
func (n *nopSectionRepo) HoldSeats(ctx context.Context, planID string, seatIDs []string, userID string, expiresAt time.Time, maxPerUser int) error {
	return nil
}
func (n *nopSectionRepo) ReleaseHold(ctx context.Context, seatIDs []string, userID string) error {
	return nil
}
func (n *nopSectionRepo) ReserveSeats(ctx context.Context, seatIDs []string, reservationID string) error {
	return nil
}
func (n *nopSectionRepo) ReleaseReservedSeats(ctx context.Context, seatIDs []string) error {
	return nil
}
func (n *nopSectionRepo) SellSeats(ctx context.Context, seatIDs []string) error { return nil }

// nopTicketClient is a stub for TicketServiceClient (not used in these tests).
type nopTicketClient struct{}

func (n *nopTicketClient) GetTicket(ctx context.Context, in *ticketsv1.GetTicketRequest, opts ...grpc.CallOption) (*ticketsv1.GetTicketResponse, error) {
	return &ticketsv1.GetTicketResponse{}, nil
}

func (n *nopTicketClient) ValidateTicketAvailability(ctx context.Context, in *ticketsv1.ValidateTicketRequest, opts ...grpc.CallOption) (*ticketsv1.ValidateTicketResponse, error) {
	return &ticketsv1.ValidateTicketResponse{}, nil
}

func (n *nopTicketClient) ReserveQuota(ctx context.Context, in *ticketsv1.ReserveQuotaRequest, opts ...grpc.CallOption) (*ticketsv1.ReserveQuotaResponse, error) {
	return &ticketsv1.ReserveQuotaResponse{}, nil
}

func (n *nopTicketClient) ReleaseReservation(ctx context.Context, in *ticketsv1.ReleaseReservationRequest, opts ...grpc.CallOption) (*ticketsv1.ReleaseReservationResponse, error) {
	return &ticketsv1.ReleaseReservationResponse{}, nil
}

func (n *nopTicketClient) FinalizeReservation(ctx context.Context, in *ticketsv1.FinalizeReservationRequest, opts ...grpc.CallOption) (*ticketsv1.FinalizeReservationResponse, error) {
	return &ticketsv1.FinalizeReservationResponse{}, nil
}

// nopPlanRepo satisfies PlanRepository with no-ops.
type nopPlanRepo struct{}

func (n *nopPlanRepo) Create(ctx context.Context, p *repository.SeatingPlan) error { return nil }
func (n *nopPlanRepo) FindByID(ctx context.Context, id string) (*repository.SeatingPlan, error) {
	return nil, repository.ErrPlanNotFound
}
func (n *nopPlanRepo) FindByIDs(_ context.Context, _ []string) ([]*repository.SeatingPlan, error) {
	return nil, nil
}
func (n *nopPlanRepo) ListByVenue(ctx context.Context, venueID, organizerID string) ([]*repository.SeatingPlan, error) {
	return nil, nil
}
func (n *nopPlanRepo) ListByTicket(ctx context.Context, ticketID, organizerID string) ([]*repository.SeatingPlan, error) {
	return nil, nil
}
func (n *nopPlanRepo) Activate(ctx context.Context, planID string, expectedVersion int) error {
	return nil
}
func (n *nopPlanRepo) Deactivate(_ context.Context, _, _ string) error { return nil }
func (n *nopPlanRepo) Update(context.Context, string, string, repository.PlanChanges) (*repository.SeatingPlan, *repository.SeatingPlan, error) {
	return nil, nil, nil
}
func (n *nopPlanRepo) ListActivePlans(_ context.Context) ([]*repository.SeatingPlan, error) {
	return nil, nil
}
func (n *nopPlanRepo) SaveLayout(_ context.Context, _, _ string, _ json.RawMessage) error {
	return nil
}

// newTestServer creates a VenueGrpcServer with the given reservation repo stub.
func newTestServer(rr repository.ReservationRepository) *grpcserver.VenueGrpcServer {
	return grpcserver.NewVenueGrpcServer(rr, &nopSectionRepo{}, &nopPlanRepo{}, &nopTicketClient{}, zap.NewNop())
}

// newTestServerWithSection creates a VenueGrpcServer with a configurable section repo.
func newTestServerWithSection(rr repository.ReservationRepository, sr repository.SectionRepository) *grpcserver.VenueGrpcServer {
	return grpcserver.NewVenueGrpcServer(rr, sr, &nopPlanRepo{}, &nopTicketClient{}, zap.NewNop())
}

// ── ReserveHeldSeats tests ────────────────────────────────────────────────────

func TestReserveHeldSeats_ShouldReturnInvalidArgument_WhenPlanIdMissing(t *testing.T) {
	srv := newTestServer(&stubReservationRepo{})
	_, err := srv.ReserveHeldSeats(context.Background(), &venuev1.ReserveHeldSeatsRequest{
		TicketId:      "ticket-1",
		ReservationId: "res-1",
		UserId:        "user-1",
		SeatIds:       []string{"seat-1"},
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestReserveHeldSeats_ShouldReturnInvalidArgument_WhenSeatIdsEmpty(t *testing.T) {
	srv := newTestServer(&stubReservationRepo{})
	_, err := srv.ReserveHeldSeats(context.Background(), &venuev1.ReserveHeldSeatsRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		ReservationId: "res-1",
		UserId:        "user-1",
		SeatIds:       nil,
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestReserveHeldSeats_ShouldReturnSuccessImmediately_WhenReservationAlreadyReserved(t *testing.T) {
	items := []repository.SeatReservationItem{
		{ReservationID: "res-1", SeatID: "seat-1", SectionID: "sec-1", Price: "50.00", SeatLabel: "A1"},
	}
	stub := &stubReservationRepo{
		findByIDFn: func(_ context.Context, id string) (*repository.SeatReservation, error) {
			return &repository.SeatReservation{
				ID:     id,
				Status: repository.ReservationStatusReserved,
				Items:  items,
			}, nil
		},
	}

	srv := newTestServer(stub)
	resp, err := srv.ReserveHeldSeats(context.Background(), &venuev1.ReserveHeldSeatsRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		ReservationId: "res-1",
		UserId:        "user-1",
		SeatIds:       []string{"seat-1"},
	})
	require.NoError(t, err)
	assert.True(t, resp.Success)
	assert.Equal(t, "res-1", resp.ReservationId)
	require.Len(t, resp.Seats, 1)
	assert.Equal(t, "seat-1", resp.Seats[0].SeatId)
	assert.Equal(t, "50.00", resp.Seats[0].Price)
}

func TestReserveHeldSeats_ShouldReturnFailedPrecondition_WhenReservationAlreadyReleased(t *testing.T) {
	stub := &stubReservationRepo{
		findByIDFn: func(_ context.Context, id string) (*repository.SeatReservation, error) {
			return &repository.SeatReservation{ID: id, Status: repository.ReservationStatusReleased}, nil
		},
	}

	srv := newTestServer(stub)
	_, err := srv.ReserveHeldSeats(context.Background(), &venuev1.ReserveHeldSeatsRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		ReservationId: "res-1",
		UserId:        "user-1",
		SeatIds:       []string{"seat-1"},
	})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestReserveHeldSeats_ShouldReturnFailedPrecondition_WhenReservationAlreadySold(t *testing.T) {
	stub := &stubReservationRepo{
		findByIDFn: func(_ context.Context, id string) (*repository.SeatReservation, error) {
			return &repository.SeatReservation{ID: id, Status: repository.ReservationStatusSold}, nil
		},
	}

	srv := newTestServer(stub)
	_, err := srv.ReserveHeldSeats(context.Background(), &venuev1.ReserveHeldSeatsRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		ReservationId: "res-1",
		UserId:        "user-1",
		SeatIds:       []string{"seat-1"},
	})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestReserveHeldSeats_ShouldSucceed_WhenSeatsAreReservable(t *testing.T) {
	stub := &stubReservationRepo{
		// No existing reservation.
		findByIDFn: func(_ context.Context, _ string) (*repository.SeatReservation, error) {
			return nil, repository.ErrReservationNotFound
		},
		atomicReserveAndFn: func(_ context.Context, seatIDs []string, r *repository.SeatReservation, _ string) error {
			r.Items = []repository.SeatReservationItem{
				{ReservationID: r.ID, SeatID: seatIDs[0], SectionID: "sec-1", Price: "75.00", SeatLabel: "B2"},
			}
			return nil
		},
	}

	expiry := time.Now().Add(10 * time.Minute)
	srv := newTestServer(stub)
	resp, err := srv.ReserveHeldSeats(context.Background(), &venuev1.ReserveHeldSeatsRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		ReservationId: "res-99",
		UserId:        "user-1",
		SeatIds:       []string{"seat-A"},
		ExpiresAt:     timestamppb.New(expiry),
	})
	require.NoError(t, err)
	assert.True(t, resp.Success)
	assert.Equal(t, "res-99", resp.ReservationId)
	require.Len(t, resp.Seats, 1)
	assert.Equal(t, "seat-A", resp.Seats[0].SeatId)
	assert.Equal(t, "75.00", resp.Seats[0].Price)
}

func TestReserveHeldSeats_ShouldReturnUnavailableSeats_WhenSeatsNotReservable(t *testing.T) {
	stub := &stubReservationRepo{
		findByIDFn: func(_ context.Context, _ string) (*repository.SeatReservation, error) {
			return nil, repository.ErrReservationNotFound
		},
		atomicReserveAndFn: func(_ context.Context, _ []string, _ *repository.SeatReservation, _ string) error {
			return repository.ErrSeatNotAvailable
		},
	}

	srv := newTestServer(stub)
	resp, err := srv.ReserveHeldSeats(context.Background(), &venuev1.ReserveHeldSeatsRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		ReservationId: "res-1",
		UserId:        "user-1",
		SeatIds:       []string{"seat-X", "seat-Y"},
	})
	require.NoError(t, err)
	assert.False(t, resp.Success)
	assert.ElementsMatch(t, []string{"seat-X", "seat-Y"}, resp.UnavailableSeatIds)
}

func TestReserveHeldSeats_ShouldReturnInternal_WhenAtomicReserveFails(t *testing.T) {
	stub := &stubReservationRepo{
		findByIDFn: func(_ context.Context, _ string) (*repository.SeatReservation, error) {
			return nil, repository.ErrReservationNotFound
		},
		atomicReserveAndFn: func(_ context.Context, _ []string, _ *repository.SeatReservation, _ string) error {
			return assert.AnError
		},
	}

	srv := newTestServer(stub)
	_, err := srv.ReserveHeldSeats(context.Background(), &venuev1.ReserveHeldSeatsRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		ReservationId: "res-1",
		UserId:        "user-1",
		SeatIds:       []string{"seat-1"},
	})
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err))
}

func TestReserveHeldSeats_ShouldReturnSuccess_WhenConcurrentDuplicateDetected(t *testing.T) {
	// When AtomicReserveAndCreate returns ErrReservationAlreadyDone the handler
	// reloads and returns success idempotently.
	items := []repository.SeatReservationItem{
		{ReservationID: "res-dup", SeatID: "seat-1", SectionID: "sec-1", Price: "50.00", SeatLabel: "A1"},
	}
	callCount := 0
	stub := &stubReservationRepo{
		findByIDFn: func(_ context.Context, id string) (*repository.SeatReservation, error) {
			callCount++
			if callCount == 1 {
				// First call: not found → proceeds to atomic.
				return nil, repository.ErrReservationNotFound
			}
			// Second call (reload after duplicate): found.
			return &repository.SeatReservation{ID: id, Status: repository.ReservationStatusReserved, Items: items}, nil
		},
		atomicReserveAndFn: func(_ context.Context, _ []string, _ *repository.SeatReservation, _ string) error {
			return repository.ErrReservationAlreadyDone
		},
	}

	srv := newTestServer(stub)
	resp, err := srv.ReserveHeldSeats(context.Background(), &venuev1.ReserveHeldSeatsRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		ReservationId: "res-dup",
		UserId:        "user-1",
		SeatIds:       []string{"seat-1"},
	})
	require.NoError(t, err)
	assert.True(t, resp.Success)
	assert.Equal(t, "res-dup", resp.ReservationId)
}

// ── ReleaseSeatReservation tests ──────────────────────────────────────────────

func TestReleaseSeatReservation_ShouldReturnInvalidArgument_WhenReservationIdMissing(t *testing.T) {
	srv := newTestServer(&stubReservationRepo{})
	_, err := srv.ReleaseSeatReservation(context.Background(), &venuev1.ReleaseSeatReservationRequest{
		ReservationId: "",
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestReleaseSeatReservation_ShouldSucceed_WhenReservationReleased(t *testing.T) {
	stub := &stubReservationRepo{
		releaseReservFn: func(_ context.Context, _, _ string) error { return nil },
	}

	srv := newTestServer(stub)
	resp, err := srv.ReleaseSeatReservation(context.Background(), &venuev1.ReleaseSeatReservationRequest{
		ReservationId: "res-1",
		Reason:        "order_cancelled",
	})
	require.NoError(t, err)
	assert.True(t, resp.Success)
}

func TestReleaseSeatReservation_ShouldSucceedIdempotently_WhenAlreadyReleased(t *testing.T) {
	stub := &stubReservationRepo{
		releaseReservFn: func(_ context.Context, _, _ string) error {
			return repository.ErrReservationAlreadyDone
		},
	}

	srv := newTestServer(stub)
	resp, err := srv.ReleaseSeatReservation(context.Background(), &venuev1.ReleaseSeatReservationRequest{
		ReservationId: "res-1",
	})
	require.NoError(t, err)
	assert.True(t, resp.Success)
}

func TestReleaseSeatReservation_ShouldReturnNotFound_WhenReservationMissing(t *testing.T) {
	stub := &stubReservationRepo{
		releaseReservFn: func(_ context.Context, _, _ string) error {
			return repository.ErrReservationNotFound
		},
	}

	srv := newTestServer(stub)
	_, err := srv.ReleaseSeatReservation(context.Background(), &venuev1.ReleaseSeatReservationRequest{
		ReservationId: "res-missing",
	})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestReleaseSeatReservation_ShouldReturnFailedPrecondition_WhenAlreadySold(t *testing.T) {
	stub := &stubReservationRepo{
		releaseReservFn: func(_ context.Context, _, _ string) error {
			return repository.ErrReservationConflict
		},
	}

	srv := newTestServer(stub)
	_, err := srv.ReleaseSeatReservation(context.Background(), &venuev1.ReleaseSeatReservationRequest{
		ReservationId: "res-sold",
	})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}

// ── FinalizeSeatReservation tests ─────────────────────────────────────────────

func TestFinalizeSeatReservation_ShouldReturnInvalidArgument_WhenReservationIdMissing(t *testing.T) {
	srv := newTestServer(&stubReservationRepo{})
	_, err := srv.FinalizeSeatReservation(context.Background(), &venuev1.FinalizeSeatReservationRequest{
		OrderId: "order-1",
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestFinalizeSeatReservation_ShouldReturnInvalidArgument_WhenOrderIdMissing(t *testing.T) {
	srv := newTestServer(&stubReservationRepo{})
	_, err := srv.FinalizeSeatReservation(context.Background(), &venuev1.FinalizeSeatReservationRequest{
		ReservationId: "res-1",
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestFinalizeSeatReservation_ShouldSucceed_WhenReservationFinalized(t *testing.T) {
	stub := &stubReservationRepo{
		finalizeReservFn: func(_ context.Context, _, _ string) error { return nil },
	}

	srv := newTestServer(stub)
	resp, err := srv.FinalizeSeatReservation(context.Background(), &venuev1.FinalizeSeatReservationRequest{
		ReservationId: "res-1",
		OrderId:       "order-1",
	})
	require.NoError(t, err)
	assert.True(t, resp.Success)
}

func TestFinalizeSeatReservation_ShouldSucceedIdempotently_WhenAlreadySold(t *testing.T) {
	stub := &stubReservationRepo{
		finalizeReservFn: func(_ context.Context, _, _ string) error {
			return repository.ErrReservationAlreadyDone
		},
	}

	srv := newTestServer(stub)
	resp, err := srv.FinalizeSeatReservation(context.Background(), &venuev1.FinalizeSeatReservationRequest{
		ReservationId: "res-1",
		OrderId:       "order-1",
	})
	require.NoError(t, err)
	assert.True(t, resp.Success)
}

func TestFinalizeSeatReservation_ShouldReturnNotFound_WhenReservationMissing(t *testing.T) {
	stub := &stubReservationRepo{
		finalizeReservFn: func(_ context.Context, _, _ string) error {
			return repository.ErrReservationNotFound
		},
	}

	srv := newTestServer(stub)
	_, err := srv.FinalizeSeatReservation(context.Background(), &venuev1.FinalizeSeatReservationRequest{
		ReservationId: "res-missing",
		OrderId:       "order-1",
	})
	require.Error(t, err)
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestFinalizeSeatReservation_ShouldReturnFailedPrecondition_WhenAlreadyReleased(t *testing.T) {
	stub := &stubReservationRepo{
		finalizeReservFn: func(_ context.Context, _, _ string) error {
			return repository.ErrReservationConflict
		},
	}

	srv := newTestServer(stub)
	_, err := srv.FinalizeSeatReservation(context.Background(), &venuev1.FinalizeSeatReservationRequest{
		ReservationId: "res-released",
		OrderId:       "order-1",
	})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}

// ── AutoAssignAndReserve tests ────────────────────────────────────────────────

func TestAutoAssignAndReserve_ShouldReturnInvalidArgument_WhenPlanIdMissing(t *testing.T) {
	srv := newTestServer(&stubReservationRepo{})
	_, err := srv.AutoAssignAndReserve(context.Background(), &venuev1.AutoAssignAndReserveRequest{
		TicketId:      "ticket-1",
		SectionId:     "section-1",
		ReservationId: "res-1",
		UserId:        "user-1",
		Quantity:      2,
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestAutoAssignAndReserve_ShouldReturnInvalidArgument_WhenQuantityIsZero(t *testing.T) {
	srv := newTestServer(&stubReservationRepo{})
	_, err := srv.AutoAssignAndReserve(context.Background(), &venuev1.AutoAssignAndReserveRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		SectionId:     "section-1",
		ReservationId: "res-1",
		UserId:        "user-1",
		Quantity:      0,
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestAutoAssignAndReserve_ShouldReturnSuccessImmediately_WhenReservationAlreadyReserved(t *testing.T) {
	items := []repository.SeatReservationItem{
		{ReservationID: "res-aa", SeatID: "s1", SectionID: "sec-1", Price: "50.00", SeatLabel: "A1"},
		{ReservationID: "res-aa", SeatID: "s2", SectionID: "sec-1", Price: "50.00", SeatLabel: "A2"},
	}
	stub := &stubReservationRepo{
		findByIDFn: func(_ context.Context, id string) (*repository.SeatReservation, error) {
			return &repository.SeatReservation{
				ID:     id,
				Status: repository.ReservationStatusReserved,
				Items:  items,
			}, nil
		},
	}

	srv := newTestServer(stub)
	resp, err := srv.AutoAssignAndReserve(context.Background(), &venuev1.AutoAssignAndReserveRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		SectionId:     "section-1",
		ReservationId: "res-aa",
		UserId:        "user-1",
		Quantity:      2,
	})
	require.NoError(t, err)
	assert.True(t, resp.Success)
	assert.Equal(t, "res-aa", resp.ReservationId)
	require.Len(t, resp.Seats, 2)
}

func TestAutoAssignAndReserve_ShouldSucceed_WhenSeatsAvailable(t *testing.T) {
	seats := []*repository.Seat{
		{ID: "s1", RowLabel: "A", ColumnNumber: 1, Status: repository.SeatStatusAvailable, SeatLabel: "A1", SectionID: "sec-1"},
		{ID: "s2", RowLabel: "A", ColumnNumber: 2, Status: repository.SeatStatusAvailable, SeatLabel: "A2", SectionID: "sec-1"},
		{ID: "s3", RowLabel: "A", ColumnNumber: 3, Status: repository.SeatStatusAvailable, SeatLabel: "A3", SectionID: "sec-1"},
	}
	secRepo := &nopSectionRepo{
		getAvailableFn: func(_ context.Context, _ string) ([]*repository.Seat, error) {
			return seats, nil
		},
	}
	stub := &stubReservationRepo{
		findByIDFn: func(_ context.Context, _ string) (*repository.SeatReservation, error) {
			return nil, repository.ErrReservationNotFound
		},
		atomicReserveAndFn: func(_ context.Context, seatIDs []string, r *repository.SeatReservation, _ string) error {
			for _, id := range seatIDs {
				r.Items = append(r.Items, repository.SeatReservationItem{
					ReservationID: r.ID, SeatID: id, SectionID: "sec-1", Price: "50.00", SeatLabel: id,
				})
			}
			return nil
		},
		freeSeats: seats,
	}

	srv := newTestServerWithSection(stub, secRepo)
	resp, err := srv.AutoAssignAndReserve(context.Background(), &venuev1.AutoAssignAndReserveRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		SectionId:     "section-1",
		ReservationId: "res-new",
		UserId:        "user-1",
		Quantity:      2,
	})
	require.NoError(t, err)
	assert.True(t, resp.Success)
	assert.Equal(t, "res-new", resp.ReservationId)
	require.Len(t, resp.Seats, 2)
}

func TestAutoAssignAndReserve_ShouldReturnSuccessFalse_WhenNotEnoughSeats(t *testing.T) {
	secRepo := &nopSectionRepo{
		getAvailableFn: func(_ context.Context, _ string) ([]*repository.Seat, error) {
			return []*repository.Seat{}, nil // no available seats
		},
	}
	stub := &stubReservationRepo{
		findByIDFn: func(_ context.Context, _ string) (*repository.SeatReservation, error) {
			return nil, repository.ErrReservationNotFound
		},
	}

	srv := newTestServerWithSection(stub, secRepo)
	resp, err := srv.AutoAssignAndReserve(context.Background(), &venuev1.AutoAssignAndReserveRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		SectionId:     "section-1",
		ReservationId: "res-fail",
		UserId:        "user-1",
		Quantity:      3,
	})
	require.NoError(t, err)
	assert.False(t, resp.Success)
}

func TestAutoAssignAndReserve_ShouldAskToRetry_WhenEveryAttemptCollidesButSeatsRemain(t *testing.T) {
	seats := []*repository.Seat{
		{ID: "s1", RowLabel: "A", ColumnNumber: 1, Status: repository.SeatStatusAvailable, SeatLabel: "A1"},
		{ID: "s2", RowLabel: "A", ColumnNumber: 2, Status: repository.SeatStatusAvailable, SeatLabel: "A2"},
	}
	secRepo := &nopSectionRepo{
		getAvailableFn: func(_ context.Context, _ string) ([]*repository.Seat, error) {
			return seats, nil
		},
	}
	attempts := 0
	stub := &stubReservationRepo{
		findByIDFn: func(_ context.Context, _ string) (*repository.SeatReservation, error) {
			return nil, repository.ErrReservationNotFound
		},
		atomicReserveAndFn: func(_ context.Context, _ []string, _ *repository.SeatReservation, _ string) error {
			attempts++
			return repository.ErrSeatNotAvailable // concurrent reservation took the seats
		},
	}

	srv := newTestServerWithSection(stub, secRepo)
	resp, err := srv.AutoAssignAndReserve(context.Background(), &venuev1.AutoAssignAndReserveRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		SectionId:     "section-1",
		ReservationId: "res-race",
		UserId:        "user-1",
		Quantity:      2,
	})
	assert.Equal(t, codes.Aborted, status.Code(err), "both seats still read as free: not sold out")
	assert.Nil(t, resp)
	assert.Equal(t, 3, attempts, "retries after a collision are bounded")
}

func TestAutoAssignAndReserve_ShouldReturnSuccessFalse_WhenCollisionsLeaveTheSectionShort(t *testing.T) {
	seats := []*repository.Seat{
		{ID: "s1", RowLabel: "A", ColumnNumber: 1, Status: repository.SeatStatusAvailable, SeatLabel: "A1"},
		{ID: "s2", RowLabel: "A", ColumnNumber: 2, Status: repository.SeatStatusAvailable, SeatLabel: "A2"},
	}
	attempts := 0
	secRepo := &nopSectionRepo{
		getAvailableFn: func(_ context.Context, _ string) ([]*repository.Seat, error) {
			if attempts == 3 {
				return seats[:1], nil // the others are really gone now
			}
			return seats, nil
		},
	}
	stub := &stubReservationRepo{
		findByIDFn: func(_ context.Context, _ string) (*repository.SeatReservation, error) {
			return nil, repository.ErrReservationNotFound
		},
		atomicReserveAndFn: func(_ context.Context, _ []string, _ *repository.SeatReservation, _ string) error {
			attempts++
			return repository.ErrSeatNotAvailable // concurrent reservation took the seats
		},
	}

	srv := newTestServerWithSection(stub, secRepo)
	resp, err := srv.AutoAssignAndReserve(context.Background(), &venuev1.AutoAssignAndReserveRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		SectionId:     "section-1",
		ReservationId: "res-race",
		UserId:        "user-1",
		Quantity:      2,
	})
	require.NoError(t, err)
	assert.False(t, resp.Success)
	assert.Equal(t, 3, attempts, "retries after a collision are bounded")
}

func TestAutoAssignAndReserve_ShouldReturnInternal_WhenAtomicReserveFails(t *testing.T) {
	seats := []*repository.Seat{
		{ID: "s1", RowLabel: "A", ColumnNumber: 1, Status: repository.SeatStatusAvailable, SeatLabel: "A1"},
	}
	secRepo := &nopSectionRepo{
		getAvailableFn: func(_ context.Context, _ string) ([]*repository.Seat, error) {
			return seats, nil
		},
	}
	stub := &stubReservationRepo{
		findByIDFn: func(_ context.Context, _ string) (*repository.SeatReservation, error) {
			return nil, repository.ErrReservationNotFound
		},
		atomicReserveAndFn: func(_ context.Context, _ []string, _ *repository.SeatReservation, _ string) error {
			return assert.AnError
		},
	}

	srv := newTestServerWithSection(stub, secRepo)
	_, err := srv.AutoAssignAndReserve(context.Background(), &venuev1.AutoAssignAndReserveRequest{
		PlanId:        "plan-1",
		TicketId:      "ticket-1",
		SectionId:     "section-1",
		ReservationId: "res-err",
		UserId:        "user-1",
		Quantity:      1,
	})
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err))
}

// order-service decides "this Idempotency-Key is dead" by matching this phrase in the
// FailedPrecondition description of both reserve RPCs. Rewording it without updating
// VenueServiceClient would turn that outcome into a generic 422.
func TestReservationReleasedSuffix_ContractValue(t *testing.T) {
	if grpcserver.ReservationReleasedSuffix != "was already released" {
		t.Fatalf("suffix changed to %q: update order-service VenueServiceClient and its contract test", grpcserver.ReservationReleasedSuffix)
	}
}

func TestReserveRpcs_ShouldCarryReleasedSuffix_WhenReservationReleasedOrExpired(t *testing.T) {
	for _, st := range []repository.ReservationStatus{repository.ReservationStatusReleased, repository.ReservationStatusExpired} {
		stub := &stubReservationRepo{
			findByIDFn: func(_ context.Context, id string) (*repository.SeatReservation, error) {
				return &repository.SeatReservation{ID: id, Status: st}, nil
			},
		}
		srv := newTestServer(stub)

		_, held := srv.ReserveHeldSeats(context.Background(), &venuev1.ReserveHeldSeatsRequest{
			PlanId: "plan-1", TicketId: "ticket-1", ReservationId: "res-1", UserId: "user-1", SeatIds: []string{"seat-1"},
		})
		_, auto := srv.AutoAssignAndReserve(context.Background(), &venuev1.AutoAssignAndReserveRequest{
			PlanId: "plan-1", TicketId: "ticket-1", SectionId: "sec-1", ReservationId: "res-1", UserId: "user-1", Quantity: 1,
		})

		for name, err := range map[string]error{"ReserveHeldSeats": held, "AutoAssignAndReserve": auto} {
			require.Error(t, err, "%s/%s", name, st)
			assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%s/%s", name, st)
			assert.True(t, strings.HasSuffix(status.Convert(err).Message(), grpcserver.ReservationReleasedSuffix),
				"%s/%s message %q", name, st, status.Convert(err).Message())
		}
	}
}

func TestAutoAssignAndReserve_ShouldNotReportSuccessWithoutSeats_WhenADuplicateCannotBeReloaded(t *testing.T) {
	lookups := 0
	rr := &stubReservationRepo{
		findByIDFn: func(_ context.Context, _ string) (*repository.SeatReservation, error) {
			lookups++
			if lookups == 1 {
				return nil, repository.ErrReservationNotFound
			}
			return nil, errors.New("connection reset")
		},
		atomicReserveAndFn: func(_ context.Context, _ []string, _ *repository.SeatReservation, _ string) error {
			return repository.ErrReservationAlreadyDone
		},
	}
	sr := &nopSectionRepo{getAvailableFn: func(context.Context, string) ([]*repository.Seat, error) {
		return []*repository.Seat{{ID: "seat-1", RowLabel: "A", ColumnNumber: 1, Status: repository.SeatStatusAvailable}}, nil
	}}

	resp, err := newTestServerWithSection(rr, sr).AutoAssignAndReserve(context.Background(), &venuev1.AutoAssignAndReserveRequest{
		PlanId: "plan-1", TicketId: "ticket-1", SectionId: "section-1", ReservationId: "res-1", UserId: "user-1", Quantity: 1,
	})

	require.Error(t, err, "got response %v", resp)
	assert.Equal(t, codes.Internal, status.Code(err))
}
