package test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"go.uber.org/zap"

	gqlgraph "github.com/acme/attendance-service/internal/graphql"
	"github.com/acme/attendance-service/internal/kafka"
	"github.com/acme/attendance-service/internal/migrations"
	"github.com/acme/attendance-service/internal/qr"
	"github.com/acme/attendance-service/internal/repository"
	pgrepo "github.com/acme/attendance-service/internal/repository/postgres"
	"github.com/acme/attendance-service/internal/service"
)

// Passes are issued the way orders.order.completed issues them, then read and
// transferred through the resolvers, against real Postgres.
func TestGraphQL_AdmissionPasses_Postgres(t *testing.T) {
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("attendance_held_passes"), tcpostgres.WithUsername("attendance_user"),
		tcpostgres.WithPassword("attendance_pass"), tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(ctx) })
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	require.NoError(t, migrations.Run(dsn, zap.NewNop()))
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	credRepo := pgrepo.NewCredentialRepo(pool)
	gen := qr.NewGenerator(checkInSigningKey)
	issuer := service.NewIssuanceService(credRepo, gen, 0, zap.NewNop())
	friend := uuid.NewString()
	svc := service.NewAttendanceServiceWithLookups(credRepo, pgrepo.NewPolicyRepo(pool), pgrepo.NewScanRepo(pool),
		nil, emailDirectory{"friend@example.com": friend})
	resolver := &gqlgraph.Resolver{Svc: svc}

	list := func(userID, ticketID string, orderID *string) (*gqlgraph.HeldAdmissionPasses, error) {
		return resolver.Query().AdmissionPasses(contextWithUserID(userID), ticketID, orderID)
	}
	numbers := func(held *gqlgraph.HeldAdmissionPasses) (got []int) {
		for _, p := range held.Passes {
			got = append(got, p.Number)
		}
		return got
	}
	order := func(ticketID, buyer string, quantity int, seatIDs ...string) string {
		orderID := uuid.NewString()
		require.NoError(t, issuer.OnOrderCompleted(ctx, kafka.OrderCompletedData{
			OrderID: orderID, UserID: buyer, TicketID: ticketID, Quantity: quantity, SeatIDs: seatIDs,
		}))
		return orderID
	}
	send := func(sender, credentialID string) {
		_, transfer, err := svc.TransferAdmissionCredential(ctx, credentialID, sender, "friend@example.com", "")
		require.NoError(t, err)
		_, err = svc.AcceptTransfer(ctx, transfer.ID, friend)
		require.NoError(t, err)
	}

	t.Run("every pass of a general-admission order is listed with its own code and number", func(t *testing.T) {
		ticket, buyer := uuid.NewString(), uuid.NewString()
		// More than ten, so numbering cannot come from sorting keys as text.
		orderID := order(ticket, buyer, 12)
		held, err := list(buyer, ticket, &orderID)
		require.NoError(t, err)
		assert.Equal(t, 12, held.IssuedCount)
		assert.Equal(t, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, numbers(held))
		tokens := map[string]bool{}
		for _, p := range held.Passes {
			require.NotNil(t, p.Pass.QRToken)
			tokens[*p.Pass.QRToken] = true
			assert.Nil(t, p.SeatID)
		}
		assert.Len(t, tokens, 12)
	})

	t.Run("seated passes carry the seat they admit to", func(t *testing.T) {
		ticket, buyer := uuid.NewString(), uuid.NewString()
		seats := []string{uuid.NewString(), uuid.NewString()}
		orderID := order(ticket, buyer, 2, seats...)
		held, err := list(buyer, ticket, &orderID)
		require.NoError(t, err)
		require.Len(t, held.Passes, 2)
		for i, p := range held.Passes {
			require.NotNil(t, p.SeatID)
			assert.Equal(t, seats[i], *p.SeatID)
		}
	})

	t.Run("a transferred pass moves to the recipient and the others keep their numbers", func(t *testing.T) {
		ticket, buyer := uuid.NewString(), uuid.NewString()
		orderID := order(ticket, buyer, 3)
		before, err := list(buyer, ticket, &orderID)
		require.NoError(t, err)
		picked := before.Passes[1].Pass.ID
		send(buyer, picked)

		mine, err := list(buyer, ticket, &orderID)
		require.NoError(t, err)
		assert.Equal(t, []int{1, 3}, numbers(mine))
		assert.Equal(t, 3, mine.IssuedCount)

		theirs, err := list(friend, ticket, nil)
		require.NoError(t, err)
		require.Len(t, theirs.Passes, 1)
		assert.Equal(t, picked, theirs.Passes[0].Pass.ID)
		assert.Equal(t, 2, theirs.Passes[0].Number)
	})

	t.Run("an order whose passes were all sent away is forbidden to its buyer, not empty", func(t *testing.T) {
		ticket, buyer := uuid.NewString(), uuid.NewString()
		orderID := order(ticket, buyer, 1)
		held, err := list(buyer, ticket, &orderID)
		require.NoError(t, err)
		send(buyer, held.Passes[0].Pass.ID)
		after, err := list(buyer, ticket, &orderID)
		require.NoError(t, err)
		assert.True(t, after.NotHeld)
		assert.Empty(t, after.Passes)
	})

	t.Run("only the holder can read an order's passes", func(t *testing.T) {
		ticket, buyer := uuid.NewString(), uuid.NewString()
		orderID := order(ticket, buyer, 2)
		unused := uuid.NewString()
		stranger := uuid.NewString()
		issued, err := list(stranger, ticket, &orderID)
		require.NoError(t, err)
		never, err := list(stranger, ticket, &unused)
		require.NoError(t, err)
		assert.Equal(t, never, issued, "a stranger cannot tell an issued order from an unused id")
		assert.False(t, issued.NotHeld)
		assert.Zero(t, issued.IssuedCount)
		_, err = list("", ticket, &orderID)
		require.ErrorContains(t, err, "unauthorized")
		others, err := list(uuid.NewString(), ticket, nil)
		require.NoError(t, err)
		assert.Empty(t, others.Passes)
		assert.Zero(t, others.IssuedCount)
	})

	t.Run("an order with a pass that has no recorded buyer says none are held, without a count", func(t *testing.T) {
		ticket, buyer := uuid.NewString(), uuid.NewString()
		orderID := order(ticket, buyer, 2)
		_, err := pool.Exec(ctx, `UPDATE admission_credentials SET buyer_user_id = NULL
			WHERE order_id = $1 AND issuance_key LIKE '%:unit:1'`, orderID)
		require.NoError(t, err)
		// One such pass is enough; the other still has its buyer.
		held, err := list(uuid.NewString(), ticket, &orderID)
		require.NoError(t, err)
		assert.True(t, held.NotHeld)
		assert.Empty(t, held.Passes)
		assert.Zero(t, held.IssuedCount)
	})

	t.Run("an order without passes yet is empty, and a malformed id is not found", func(t *testing.T) {
		notYet := uuid.NewString()
		held, err := list(uuid.NewString(), uuid.NewString(), &notYet)
		require.NoError(t, err)
		assert.Empty(t, held.Passes)
		assert.False(t, held.NotHeld)
		_, err = list(uuid.NewString(), "nope", nil)
		require.ErrorContains(t, err, "not found")
	})
}

// emailDirectory resolves recipient emails to user ids.
type emailDirectory map[string]string

func (d emailDirectory) LookupUserIDByEmail(_ context.Context, email, _, _ string) (string, error) {
	id, ok := d[email]
	if !ok {
		return "", repository.ErrNotFound
	}
	return id, nil
}
