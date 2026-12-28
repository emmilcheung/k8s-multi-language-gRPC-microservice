package grpcserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime/debug"
	"slices"
	"time"

	"github.com/acme/venue-service/internal/autoassign"
	"github.com/acme/venue-service/internal/repository"
	"github.com/google/uuid"
	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/recovery"
	ticketsv1 "github.com/org/ticketing/libs/grpc-stubs/go/tickets/v1"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ReservationReleasedSuffix ends the FailedPrecondition message returned when a reserve
// targets a RELEASED or EXPIRED reservation. order-service matches it
// (VenueServiceClient) to turn the failure into IDEMPOTENCY_KEY_EXHAUSTED.
const ReservationReleasedSuffix = "was already released"

// SeatLimitExceededMessage is the FailedPrecondition message for a reserve that
// would take the buyer past the ticket's maxPerUser. order-service matches it
// (VenueServiceClient) to answer with the same purchase-limit error as GA.
const SeatLimitExceededMessage = "per-buyer seat limit reached"

// VenueGrpcServer implements the generated VenueServiceServer interface.
// It implements the seated reservation lifecycle RPCs and AutoAssignAndReserve.
type VenueGrpcServer struct {
	venuev1.UnimplementedVenueServiceServer
	reservationRepo repository.ReservationRepository
	sectionRepo     repository.SectionRepository
	planRepo        repository.PlanRepository
	ticketClient    TicketLookupClient
	log             *zap.Logger

	// seatLimitEnforced applies the ticket's maxPerUser to seated reserves.
	seatLimitEnforced bool
}

// EnforceSeatLimit makes reserves respect the ticket's maxPerUser. It stays off
// until the seated tickets' limits have been reviewed, because ticket-service
// defaults maxPerUser to 1.
func (s *VenueGrpcServer) EnforceSeatLimit() {
	s.seatLimitEnforced = true
}

func (s *VenueGrpcServer) seatLimit(ticket *ticketsv1.GetTicketResponse) int {
	if !s.seatLimitEnforced {
		return 0
	}
	return int(ticket.MaxPerUser)
}

// NewVenueGrpcServer creates a new gRPC server bound to the given repositories.
func NewVenueGrpcServer(
	reservationRepo repository.ReservationRepository,
	sectionRepo repository.SectionRepository,
	planRepo repository.PlanRepository,
	ticketClient TicketLookupClient,
	log *zap.Logger,
) *VenueGrpcServer {
	return &VenueGrpcServer{
		reservationRepo: reservationRepo,
		sectionRepo:     sectionRepo,
		planRepo:        planRepo,
		ticketClient:    ticketClient,
		log:             log,
	}
}

// ReserveHeldSeats converts a set of held (or still-available) seats into a
// durable reservation keyed by reservationId.
//
// Idempotent: if the reservationId already exists and is RESERVED, success is
// returned immediately with the existing seat details.
func (s *VenueGrpcServer) ReserveHeldSeats(ctx context.Context, req *venuev1.ReserveHeldSeatsRequest) (*venuev1.ReserveHeldSeatsResponse, error) {
	if req.PlanId == "" || req.TicketId == "" || req.ReservationId == "" || req.UserId == "" {
		return nil, status.Error(codes.InvalidArgument, "plan_id, ticket_id, reservation_id, and user_id are required")
	}
	if len(req.SeatIds) == 0 {
		return nil, status.Error(codes.InvalidArgument, "seat_ids must not be empty")
	}

	// Idempotency: check whether a reservation for this ID already exists.
	existing, err := s.reservationRepo.FindReservationByID(ctx, req.ReservationId)
	if err == nil {
		switch existing.Status {
		case repository.ReservationStatusReserved:
			return &venuev1.ReserveHeldSeatsResponse{
				Success:       true,
				ReservationId: existing.ID,
				Seats:         toSeatDetails(existing.Items),
			}, nil
		case repository.ReservationStatusReleased, repository.ReservationStatusExpired:
			return nil, status.Errorf(codes.FailedPrecondition,
				"reservation %s %s", req.ReservationId, ReservationReleasedSuffix)
		case repository.ReservationStatusSold:
			return nil, status.Errorf(codes.FailedPrecondition,
				"reservation %s was already sold", req.ReservationId)
		}
	} else if err != repository.ErrReservationNotFound {
		s.log.Error("ReserveHeldSeats: lookup failed", zap.Error(err),
			zap.String("reservationId", req.ReservationId))
		return nil, status.Error(codes.Internal, "internal error")
	}

	// Build the reservation domain object.
	var expiresAt *time.Time
	if req.ExpiresAt != nil {
		t := req.ExpiresAt.AsTime()
		expiresAt = &t
	}

	res := &repository.SeatReservation{
		ID:        req.ReservationId,
		PlanID:    req.PlanId,
		TicketID:  req.TicketId,
		UserID:    req.UserId,
		Status:    repository.ReservationStatusReserved,
		ExpiresAt: expiresAt,
		// SectionID is intentionally left empty for manual-pick reservations
		// spanning multiple sections; it is captured per-item.
	}

	// Fetch ticket price from ticket-service for price fallback resolution.
	ticketResp, err := s.ticketClient.GetTicket(ctx, &ticketsv1.GetTicketRequest{TicketId: req.TicketId})
	if err != nil {
		switch {
		case errors.Is(err, ErrTicketServiceUnavailable):
			s.log.Error("ReserveHeldSeats: ticket-service unavailable", zap.Error(err),
				zap.String("ticketId", req.TicketId))
			return nil, status.Error(codes.Unavailable, "ticket-service unavailable")
		case errors.Is(err, ErrTicketServiceTimeout):
			s.log.Error("ReserveHeldSeats: ticket-service timeout", zap.Error(err),
				zap.String("ticketId", req.TicketId))
			return nil, status.Error(codes.DeadlineExceeded, "ticket-service deadline exceeded")
		}
		s.log.Error("ReserveHeldSeats: GetTicket failed", zap.Error(err),
			zap.String("ticketId", req.TicketId))
		return nil, status.Error(codes.Internal, "internal error")
	}

	// Atomic: lock seats, transition HELD/AVAILABLE → RESERVED, write ledger.
	// ticketResp.Price is passed for price fallback resolution.
	if err := s.reservationRepo.AtomicReserveAndCreate(ctx, req.SeatIds, res, ticketResp.Price, s.seatLimit(ticketResp)); err != nil {
		switch err {
		case repository.ErrPlanNotActive:
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		case repository.ErrSeatLimitExceeded:
			return nil, status.Error(codes.FailedPrecondition, SeatLimitExceededMessage)
		case repository.ErrSeatNotAvailable:
			// Return success=false with the full list so the caller can inspect.
			return &venuev1.ReserveHeldSeatsResponse{
				Success:            false,
				UnavailableSeatIds: req.SeatIds,
			}, nil
		case repository.ErrReservationAlreadyDone:
			// Concurrent duplicate — treat as idempotent success but reload items.
			if loaded, loadErr := s.reservationRepo.FindReservationByID(ctx, req.ReservationId); loadErr == nil {
				return &venuev1.ReserveHeldSeatsResponse{
					Success:       true,
					ReservationId: loaded.ID,
					Seats:         toSeatDetails(loaded.Items),
				}, nil
			}
			return &venuev1.ReserveHeldSeatsResponse{
				Success:       true,
				ReservationId: req.ReservationId,
			}, nil
		default:
			s.log.Error("ReserveHeldSeats: atomic reserve failed", zap.Error(err),
				zap.String("reservationId", req.ReservationId),
				zap.String("planId", req.PlanId))
			return nil, status.Error(codes.Internal, "internal error")
		}
	}

	return &venuev1.ReserveHeldSeatsResponse{
		Success:       true,
		ReservationId: res.ID,
		Seats:         toSeatDetails(res.Items),
	}, nil
}

// AutoAssignAndReserve selects the best available block of seats in the given
// section and atomically reserves them.
//
// Seated requests preflight the section before queuing for best-block selection.
// Standing places are interchangeable, so only read the requested quantity
// once the section's turn arrives. Both paths share the same reservation ledger.
func (s *VenueGrpcServer) AutoAssignAndReserve(ctx context.Context, req *venuev1.AutoAssignAndReserveRequest) (*venuev1.AutoAssignAndReserveResponse, error) {
	if req.PlanId == "" || req.TicketId == "" || req.SectionId == "" || req.ReservationId == "" || req.UserId == "" {
		return nil, status.Error(codes.InvalidArgument,
			"plan_id, ticket_id, section_id, reservation_id, and user_id are required")
	}
	if req.Quantity <= 0 {
		return nil, status.Error(codes.InvalidArgument, "quantity must be greater than zero")
	}

	// Idempotency: check whether a reservation for this ID already exists.
	if resp, err := s.existingAutoAssignment(ctx, req.ReservationId); resp != nil || err != nil {
		return resp, err
	}

	section, err := s.sectionRepo.FindSectionByID(ctx, req.SectionId)
	if err != nil && !errors.Is(err, repository.ErrSectionNotFound) {
		return nil, status.Error(codes.Internal, "section lookup failed")
	}
	var gaQuantity int32
	choose := func(seats []*repository.Seat) ([]string, error) {
		return autoassign.FindBestBlock(seats, int(req.Quantity))
	}
	if section != nil && section.Type == repository.SectionTypeGA {
		gaQuantity = req.Quantity
		choose = func(seats []*repository.Seat) ([]string, error) {
			if len(seats) < int(req.Quantity) {
				return nil, autoassign.ErrNotEnoughSeats
			}
			ids := make([]string, req.Quantity)
			for i := range ids {
				ids[i] = seats[i].ID
			}
			return ids, nil
		}
	} else {
		// Keep the existing availability response for missing or empty sections.
		available, err := s.sectionRepo.GetAvailableSeatsInSection(ctx, req.SectionId)
		if errors.Is(err, repository.ErrSectionNotFound) {
			return nil, status.Errorf(codes.NotFound, "section not found: %s", req.SectionId)
		}
		if err != nil {
			s.log.Error("AutoAssignAndReserve: GetAvailableSeatsInSection failed", zap.Error(err))
			return nil, status.Error(codes.Internal, "internal error")
		}
		if _, err := choose(available); errors.Is(err, autoassign.ErrNotEnoughSeats) {
			return s.refuseAutoAssign(ctx, req.ReservationId)
		} else if err != nil {
			return nil, status.Error(codes.Internal, "seat selection failed")
		}
	}

	// Build reservation domain object.
	var expiresAt *time.Time
	if req.ExpiresAt != nil {
		t := req.ExpiresAt.AsTime()
		expiresAt = &t
	}

	res := &repository.SeatReservation{
		ID:         req.ReservationId,
		PlanID:     req.PlanId,
		TicketID:   req.TicketId,
		UserID:     req.UserId,
		SectionID:  req.SectionId,
		GAQuantity: gaQuantity,
		Status:     repository.ReservationStatusReserved,
		ExpiresAt:  expiresAt,
	}

	// Fetch ticket price from ticket-service for price fallback resolution.
	ticketResp, err := s.ticketClient.GetTicket(ctx, &ticketsv1.GetTicketRequest{TicketId: req.TicketId})
	if err != nil {
		switch {
		case errors.Is(err, ErrTicketServiceUnavailable):
			s.log.Error("AutoAssignAndReserve: ticket-service unavailable", zap.Error(err),
				zap.String("ticketId", req.TicketId))
			return nil, status.Error(codes.Unavailable, "ticket-service unavailable")
		case errors.Is(err, ErrTicketServiceTimeout):
			s.log.Error("AutoAssignAndReserve: ticket-service timeout", zap.Error(err),
				zap.String("ticketId", req.TicketId))
			return nil, status.Error(codes.DeadlineExceeded, "ticket-service deadline exceeded")
		}
		s.log.Error("AutoAssignAndReserve: GetTicket failed", zap.Error(err),
			zap.String("ticketId", req.TicketId))
		return nil, status.Error(codes.Internal, "internal error")
	}

	limit := s.seatLimit(ticketResp)
	if gaQuantity > 0 {
		// Standing zones share the event cap independently of the seated switch.
		limit = int(ticketResp.MaxPerUser)
	}

	// Choose and reserve in one step. ticketResp.Price is passed for price
	// fallback resolution.
	for attempt := 1; ; attempt++ {
		err = s.reservationRepo.AutoAssignAndCreate(ctx, res, ticketResp.Price, limit, choose)
		if !errors.Is(err, repository.ErrSeatNotAvailable) || attempt == autoAssignAttempts {
			break
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, autoassign.ErrNotEnoughSeats):
			return s.refuseAutoAssign(ctx, req.ReservationId)
		case errors.Is(err, repository.ErrSeatNotAvailable):
			return s.contendedAutoAssign(ctx, req, choose)
		case errors.Is(err, repository.ErrPlanNotActive):
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		case errors.Is(err, repository.ErrSeatLimitExceeded):
			return nil, status.Error(codes.FailedPrecondition, SeatLimitExceededMessage)
		case errors.Is(err, repository.ErrReservationAlreadyDone):
			// Concurrent duplicate: answer with what it reserved, never a bare success.
			if resp, err := s.existingAutoAssignment(ctx, req.ReservationId); resp != nil || err != nil {
				return resp, err
			}
			s.log.Error("AutoAssignAndReserve: duplicate reservation not found",
				zap.String("reservationId", req.ReservationId))
			return nil, status.Error(codes.Internal, "internal error")
		case ctx.Err() != nil:
			return nil, status.FromContextError(ctx.Err()).Err()
		default:
			s.log.Error("AutoAssignAndReserve: atomic reserve failed", zap.Error(err),
				zap.String("reservationId", req.ReservationId),
				zap.String("planId", req.PlanId))
			return nil, status.Error(codes.Internal, "internal error")
		}
	}

	s.log.Info("AutoAssignAndReserve: reservation created",
		zap.String("reservationId", res.ID),
		zap.String("planId", req.PlanId),
		zap.String("sectionId", req.SectionId),
		zap.Int32("quantity", req.Quantity),
	)

	return &venuev1.AutoAssignAndReserveResponse{
		Success:       true,
		ReservationId: res.ID,
		Seats:         toSeatDetails(res.Items),
	}, nil
}

// autoAssignAttempts bounds the retries when a hold or manual reserve takes a
// chosen seat first. Other auto-assigns cannot: they wait their turn.
const autoAssignAttempts = 3

// existingAutoAssignment answers for a reservationId that already exists. It
// returns nil, nil when there is none.
func (s *VenueGrpcServer) existingAutoAssignment(ctx context.Context, reservationID string) (*venuev1.AutoAssignAndReserveResponse, error) {
	existing, err := s.reservationRepo.FindReservationByID(ctx, reservationID)
	if err != nil {
		if err == repository.ErrReservationNotFound {
			return nil, nil
		}
		s.log.Error("AutoAssignAndReserve: lookup failed", zap.Error(err),
			zap.String("reservationId", reservationID))
		return nil, status.Error(codes.Internal, "internal error")
	}
	switch existing.Status {
	case repository.ReservationStatusReleased, repository.ReservationStatusExpired:
		return nil, status.Errorf(codes.FailedPrecondition,
			"reservation %s %s", reservationID, ReservationReleasedSuffix)
	case repository.ReservationStatusSold:
		return nil, status.Errorf(codes.FailedPrecondition,
			"reservation %s was already sold", reservationID)
	}
	return &venuev1.AutoAssignAndReserveResponse{
		Success:       true,
		ReservationId: existing.ID,
		Seats:         toSeatDetails(existing.Items),
	}, nil
}

// contendedAutoAssign answers a request whose every attempt lost its seats to
// another buyer. It says the section is short only if it is short now;
// otherwise the caller gets Aborted, meaning try again.
func (s *VenueGrpcServer) contendedAutoAssign(ctx context.Context, req *venuev1.AutoAssignAndReserveRequest, choose repository.SeatChooser) (*venuev1.AutoAssignAndReserveResponse, error) {
	seats, err := s.sectionRepo.GetAvailableSeatsInSection(ctx, req.SectionId)
	if err != nil {
		s.log.Error("AutoAssignAndReserve: GetAvailableSeatsInSection failed", zap.Error(err),
			zap.String("sectionId", req.SectionId))
		return nil, status.Error(codes.Internal, "internal error")
	}
	if _, err := choose(seats); errors.Is(err, autoassign.ErrNotEnoughSeats) {
		return s.refuseAutoAssign(ctx, req.ReservationId)
	}
	if resp, err := s.existingAutoAssignment(ctx, req.ReservationId); resp != nil || err != nil {
		return resp, err
	}
	return nil, status.Error(codes.Aborted, "seats are being taken by other buyers, try again")
}

// refuseAutoAssign reports that the section cannot supply the seats, unless a
// duplicate of this request is what took them.
func (s *VenueGrpcServer) refuseAutoAssign(ctx context.Context, reservationID string) (*venuev1.AutoAssignAndReserveResponse, error) {
	if resp, err := s.existingAutoAssignment(ctx, reservationID); resp != nil || err != nil {
		return resp, err
	}
	return &venuev1.AutoAssignAndReserveResponse{Success: false}, nil
}

// ReleaseSeatReservation transitions a reservation RESERVED → RELEASED and
// restores seats to AVAILABLE.
//
// Idempotent: already-released reservations return success.
func (s *VenueGrpcServer) ReleaseSeatReservation(ctx context.Context, req *venuev1.ReleaseSeatReservationRequest) (*venuev1.ReleaseSeatReservationResponse, error) {
	if req.ReservationId == "" {
		return nil, status.Error(codes.InvalidArgument, "reservation_id is required")
	}

	if err := s.reservationRepo.ReleaseReservation(ctx, req.ReservationId, req.Reason); err != nil {
		switch err {
		case repository.ErrReservationAlreadyDone:
			// Already released — idempotent success.
			return &venuev1.ReleaseSeatReservationResponse{Success: true}, nil
		case repository.ErrReservationNotFound:
			return nil, status.Errorf(codes.NotFound, "reservation not found: %s", req.ReservationId)
		case repository.ErrReservationConflict:
			return nil, status.Errorf(codes.FailedPrecondition,
				"reservation %s is already sold and cannot be released", req.ReservationId)
		default:
			s.log.Error("ReleaseSeatReservation failed", zap.Error(err),
				zap.String("reservationId", req.ReservationId))
			return nil, status.Error(codes.Internal, "internal error")
		}
	}

	s.log.Info("ReleaseSeatReservation: reservation released",
		zap.String("reservationId", req.ReservationId),
		zap.String("reason", req.Reason))
	return &venuev1.ReleaseSeatReservationResponse{Success: true}, nil
}

// FinalizeSeatReservation transitions a reservation RESERVED → SOLD and
// records the orderId.
//
// Idempotent: already-sold reservations return success.
func (s *VenueGrpcServer) FinalizeSeatReservation(ctx context.Context, req *venuev1.FinalizeSeatReservationRequest) (*venuev1.FinalizeSeatReservationResponse, error) {
	if req.ReservationId == "" || req.OrderId == "" {
		return nil, status.Error(codes.InvalidArgument, "reservation_id and order_id are required")
	}

	if err := s.reservationRepo.FinalizeReservation(ctx, req.ReservationId, req.OrderId); err != nil {
		switch err {
		case repository.ErrReservationAlreadyDone:
			// Already sold — idempotent success.
			return &venuev1.FinalizeSeatReservationResponse{Success: true}, nil
		case repository.ErrReservationNotFound:
			return nil, status.Errorf(codes.NotFound, "reservation not found: %s", req.ReservationId)
		case repository.ErrReservationConflict:
			return nil, status.Errorf(codes.FailedPrecondition,
				"reservation %s was released and cannot be finalized", req.ReservationId)
		default:
			s.log.Error("FinalizeSeatReservation failed", zap.Error(err),
				zap.String("reservationId", req.ReservationId),
				zap.String("orderId", req.OrderId))
			return nil, status.Error(codes.Internal, "internal error")
		}
	}

	s.log.Info("FinalizeSeatReservation: reservation finalized",
		zap.String("reservationId", req.ReservationId),
		zap.String("orderId", req.OrderId))
	return &venuev1.FinalizeSeatReservationResponse{Success: true}, nil
}

// GetSeatingPlan returns the plan metadata including status and attached ticket.
// Fully implemented.
func (s *VenueGrpcServer) GetSeatingPlan(ctx context.Context, req *venuev1.GetSeatingPlanRequest) (*venuev1.GetSeatingPlanResponse, error) {
	if req.PlanId == "" {
		return nil, status.Error(codes.InvalidArgument, "plan_id is required")
	}

	plan, err := s.planRepo.FindByID(ctx, req.PlanId)
	if err != nil {
		if err == repository.ErrPlanNotFound {
			return nil, status.Errorf(codes.NotFound, "seating plan not found: %s", req.PlanId)
		}
		s.log.Error("grpc GetSeatingPlan failed", zap.Error(err), zap.String("planId", req.PlanId))
		return nil, status.Error(codes.Internal, "internal error")
	}

	return &venuev1.GetSeatingPlanResponse{
		PlanId:         plan.ID,
		TicketId:       plan.TicketID,
		Status:         string(plan.Status),
		AssignmentMode: plan.AssignmentMode,
		PricingMode:    plan.PricingMode,
		ReplacesPlanId: plan.ReplacesPlanID,
	}, nil
}

// toSeatDetails converts reservation items into the proto SeatDetail slice.
func toSeatDetails(items []repository.SeatReservationItem) []*venuev1.SeatDetail {
	details := make([]*venuev1.SeatDetail, len(items))
	for i, item := range items {
		details[i] = &venuev1.SeatDetail{
			SeatId:    item.SeatID,
			SectionId: item.SectionID,
			SeatLabel: item.SeatLabel,
			Price:     item.Price,
		}
	}
	return details
}

// Start binds and starts the gRPC server on the given address. It blocks until
// the context is cancelled, then performs a graceful stop.
func Start(ctx context.Context, addr string, srv *VenueGrpcServer, log *zap.Logger) error {
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("grpc listen %s: %w", addr, err)
	}

	recoveryHandler := func(p any) error {
		log.Error("gRPC handler panic",
			zap.Any("panic", p),
			zap.String("stack", string(debug.Stack())),
		)
		return status.Errorf(codes.Internal, "internal server error")
	}
	recoveryOpt := recovery.WithRecoveryHandler(recoveryHandler)

	loggingInterceptor := func(
		ctx context.Context,
		req any,
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		start := time.Now()

		if dl, ok := ctx.Deadline(); ok && time.Now().After(dl) {
			log.Warn("gRPC request arrived with expired deadline",
				zap.String("method", info.FullMethod),
			)
			return nil, status.Errorf(codes.DeadlineExceeded, "deadline exceeded before handler started")
		}

		resp, err := handler(ctx, req)
		duration := time.Since(start)

		code := codes.OK
		if err != nil {
			code = status.Code(err)
		}

		logFn := log.Info
		if err != nil {
			logFn = log.Error
		}
		logFn("gRPC request",
			zap.String("method", info.FullMethod),
			zap.Duration("duration", duration),
			zap.String("code", code.String()),
			zap.Error(err),
		)
		return resp, err
	}

	grpcServer := grpc.NewServer(
		grpc.StatsHandler(otelgrpc.NewServerHandler()),
		grpc.ChainUnaryInterceptor(
			loggingInterceptor,
			recovery.UnaryServerInterceptor(recoveryOpt),
		),
	)
	venuev1.RegisterVenueServiceServer(grpcServer, srv)

	log.Info("gRPC server listening", zap.String("addr", addr))

	errCh := make(chan error, 1)
	go func() {
		if err := grpcServer.Serve(lis); err != nil {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("stopping gRPC server")
		grpcServer.GracefulStop()
		return nil
	case err := <-errCh:
		return err
	}
}

type offerReader interface {
	ListPlanOffers(context.Context, []string) ([]repository.PlanOffer, error)
}

// ListPlanOffers answers each id as the caller spelled it. PostgreSQL returns ids in
// lower case and refuses the whole list if one is not a UUID, so an unreadable id
// is left out like an unknown plan.
func (s *VenueGrpcServer) ListPlanOffers(ctx context.Context, req *venuev1.ListPlanOffersRequest) (*venuev1.ListPlanOffersResponse, error) {
	if len(req.PlanIds) > 500 {
		return nil, status.Error(codes.InvalidArgument, "at most 500 plans")
	}
	reader, ok := s.sectionRepo.(offerReader)
	if !ok {
		return nil, status.Error(codes.Unavailable, "plan offers unavailable")
	}
	asked := map[string][]string{}
	ids := make([]string, 0, len(req.PlanIds))
	for _, raw := range req.PlanIds {
		id, err := uuid.Parse(raw)
		if err != nil {
			s.log.Warn("ignoring an unreadable plan id", zap.String("planId", raw))
			continue
		}
		key := id.String()
		if asked[key] == nil {
			ids = append(ids, key)
		}
		if !slices.Contains(asked[key], raw) {
			asked[key] = append(asked[key], raw)
		}
	}
	offers, err := reader.ListPlanOffers(ctx, ids)
	if err != nil {
		s.log.Error("list plan offers", zap.Error(err))
		return nil, status.Error(codes.Internal, "unable to read plan offers")
	}
	out := &venuev1.ListPlanOffersResponse{}
	for _, o := range offers {
		for _, id := range asked[o.PlanID] {
			out.Offers = append(out.Offers, &venuev1.PlanOffer{PlanId: id, LowestZonePrice: o.LowestZonePrice, SellsAtEventPrice: o.SellsAtEventPrice})
		}
	}
	return out, nil
}
