package grpcserver

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/acme/ticket-service/internal/repository"
	v1 "github.com/org/ticketing/libs/grpc-stubs/go/tickets/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// dupRepo simulates a CreateReservation that hits a duplicate reservationId.
type dupRepo struct {
	repository.TicketRepository
	createErr error
	existing  *repository.TicketReservation
}

func (r *dupRepo) FindByID(context.Context, string) (*repository.Ticket, error) {
	return &repository.Ticket{ID: "t1", Quota: 10, MaxPerUser: 4}, nil
}

// FindByID stands for a stale cached read (nothing reserved yet); the uncached
// read sees the reservation.
func (r *dupRepo) FindByIDUncached(context.Context, string) (*repository.Ticket, error) {
	return &repository.Ticket{ID: "t1", Quota: 10, Reserved: 2, MaxPerUser: 4}, nil
}

func (r *dupRepo) CreateReservation(context.Context, *repository.TicketReservation) error {
	return r.createErr
}

func (r *dupRepo) FindReservationByID(context.Context, string) (*repository.TicketReservation, error) {
	return r.existing, nil
}

func reserve(t *testing.T, repo *dupRepo) (*v1.ReserveQuotaResponse, error) {
	t.Helper()
	s := NewTicketGrpcServer(repo, zap.NewNop())
	return s.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{
		TicketId: "t1", ReservationId: "r1", UserId: "u1", Quantity: 2,
	})
}

func existing(st repository.ReservationStatus) *repository.TicketReservation {
	return &repository.TicketReservation{ID: "r1", TicketID: "t1", UserID: "u1", Quantity: 2, Status: st}
}

// an Idempotency-Key retry may reuse only a live reservation. Accepting a dead one
// would let order-service create an order on inventory that is no longer held (oversell).
func TestReserveQuota_DuplicateReserved_IsIdempotentSuccess(t *testing.T) {
	resp, err := reserve(t, &dupRepo{createErr: errors.New("E11000 duplicate key"), existing: existing(repository.ReservationStatusReserved)})
	if err != nil || !resp.Success {
		t.Fatalf("want idempotent success, got resp=%v err=%v", resp, err)
	}
}

// Remaining must come from a read that bypasses the ticket cache, on a plain
// create and on a replay of a live reservation alike.
func TestReserveQuota_SuccessAndReplay_ReportRemainingFromUncachedRead(t *testing.T) {
	for name, repo := range map[string]*dupRepo{
		"create": {},
		"replay": {createErr: errors.New("E11000 duplicate key"), existing: existing(repository.ReservationStatusReserved)},
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := reserve(t, repo)
			if err != nil || resp.Remaining != 8 {
				t.Fatalf("want remaining 8, got resp=%v err=%v", resp, err)
			}
		})
	}
}

func TestReserveQuota_DuplicateNotReserved_IsFailedPreconditionWithPrefix(t *testing.T) {
	for _, st := range []repository.ReservationStatus{
		repository.ReservationStatusReleased, repository.ReservationStatusExpired, repository.ReservationStatusSold,
	} {
		t.Run(string(st), func(t *testing.T) {
			_, err := reserve(t, &dupRepo{createErr: errors.New("E11000 duplicate key"), existing: existing(st)})
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("want FailedPrecondition, got %v", err)
			}
			if !strings.HasPrefix(status.Convert(err).Message(), ReservationInactivePrefix) {
				t.Fatalf("message %q lacks prefix %q", status.Convert(err).Message(), ReservationInactivePrefix)
			}
		})
	}
}

// order-service tells this signal apart from the purchase-limit 422 by prefix; the two must not collide.
func TestReserveQuota_PurchaseLimitMessage_DoesNotCarryInactivePrefix(t *testing.T) {
	_, err := reserve(t, &dupRepo{createErr: repository.ErrPerUserLimitExceeded})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("want FailedPrecondition, got %v", err)
	}
	if strings.HasPrefix(status.Convert(err).Message(), ReservationInactivePrefix) {
		t.Fatalf("purchase-limit message must not start with the inactive prefix: %q", status.Convert(err).Message())
	}
}

// Contract with order-service TicketServiceClient.RESERVATION_INACTIVE_PREFIX (copied literally there).
func TestReservationInactivePrefix_ContractValue(t *testing.T) {
	if ReservationInactivePrefix != "reservation no longer active: " {
		t.Fatalf("prefix changed to %q: update order-service TicketServiceClient.RESERVATION_INACTIVE_PREFIX and its contract test", ReservationInactivePrefix)
	}
}

// seating-plan writes in venue-service decide ownership from the ticket's account,
// so GetTicket has to tell them which account owns it.
func TestGetTicket_TellsCallersWhichAccountOwnsTheTicket(t *testing.T) {
	repo := &accountRepo{accountID: "9f1c2b3a-0000-4000-8000-000000000001"}
	s := NewTicketGrpcServer(repo, zap.NewNop())
	resp, err := s.GetTicket(context.Background(), &v1.GetTicketRequest{TicketId: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.AccountId != repo.accountID {
		t.Fatalf("want account %q, got %q", repo.accountID, resp.AccountId)
	}
}

type accountRepo struct {
	repository.TicketRepository
	accountID string
}

func (r *accountRepo) FindByIDUncached(context.Context, string) (*repository.Ticket, error) {
	return &repository.Ticket{ID: "t1", AccountID: r.accountID}, nil
}

// A create that fenced itself leaves a RELEASED row carrying its own hold token;
// that must read as a failed create (Internal), not as an inactive earlier reservation.
type ownFenceRepo struct{ dupRepo }

func (r *ownFenceRepo) CreateReservation(_ context.Context, res *repository.TicketReservation) error {
	res.HoldToken = "tok"
	return errors.New("insert reservation: context deadline exceeded")
}

func TestReserveQuota_OwnFenceRow_IsInternal(t *testing.T) {
	ex := existing(repository.ReservationStatusReleased)
	ex.AbortToken = "tok"
	s := NewTicketGrpcServer(&ownFenceRepo{dupRepo{existing: ex}}, zap.NewNop())
	_, err := s.ReserveQuota(context.Background(), &v1.ReserveQuotaRequest{
		TicketId: "t1", ReservationId: "r1", UserId: "u1", Quantity: 2,
	})
	if status.Code(err) != codes.Internal {
		t.Fatalf("want Internal, got %v", err)
	}
}

type attachedRepo struct{ dupRepo }

func (*attachedRepo) FindByIDUncached(context.Context, string) (*repository.Ticket, error) {
	return &repository.Ticket{ID: "t1", SeatingPlanID: "attached"}, nil
}

func TestOrderGuardsUseCurrentAttachmentEvenWhenCacheSaysGA(t *testing.T) {
	s := NewTicketGrpcServer(&attachedRepo{}, zap.NewNop())
	ctx := context.Background()
	ticket, err := s.GetTicket(ctx, &v1.GetTicketRequest{TicketId: "t1"})
	if err != nil || ticket.GetSeatingPlanId() != "attached" {
		t.Errorf("expected current plan, got %v, %v", ticket, err)
	}
	_, err = s.ReserveQuota(ctx, &v1.ReserveQuotaRequest{
		TicketId: "t1", ReservationId: "r1", UserId: "u1", Quantity: 1,
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("expected GA rejection, got %v", err)
	}
}
