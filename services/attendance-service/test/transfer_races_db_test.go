package test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"go.uber.org/zap"

	gqlgraph "github.com/acme/attendance-service/internal/graphql"
	"github.com/acme/attendance-service/internal/kafka"
	"github.com/acme/attendance-service/internal/migrations"
	"github.com/acme/attendance-service/internal/qr"
	pgrepo "github.com/acme/attendance-service/internal/repository/postgres"
	"github.com/acme/attendance-service/internal/service"
)

// A pass changes hands or is used only once, whichever of those is asked for and
// however close together. Real Postgres, because the rule rests on row locks.
func TestTransferRaces_Postgres(t *testing.T) {
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("attendance_transfers"), tcpostgres.WithUsername("attendance_user"),
		tcpostgres.WithPassword("attendance_pass"), tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(ctx) })
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable", "pool_max_conns=20")
	require.NoError(t, err)
	require.NoError(t, migrations.Run(dsn[:len(dsn)-len("&pool_max_conns=20")], zap.NewNop()))
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	credRepo := pgrepo.NewCredentialRepo(pool)
	issuer := service.NewIssuanceService(credRepo, qr.NewGenerator(checkInSigningKey), 0, zap.NewNop())
	friend, other := uuid.NewString(), uuid.NewString()
	svc := service.NewAttendanceServiceWithLookups(credRepo, pgrepo.NewPolicyRepo(pool), pgrepo.NewScanRepo(pool),
		nil, emailDirectory{"friend@example.com": friend, "other@example.com": other})

	// pass issues an order and returns the id of its first pass and its buyer.
	pass := func() (credentialID, buyer string) {
		buyer = uuid.NewString()
		orderID := uuid.NewString()
		require.NoError(t, issuer.OnOrderCompleted(ctx, kafka.OrderCompletedData{
			OrderID: orderID, UserID: buyer, TicketID: uuid.NewString(), Quantity: 1,
		}))
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT id FROM admission_credentials WHERE order_id = $1`, orderID).Scan(&credentialID))
		return credentialID, buyer
	}
	send := func(sender, credentialID, email string) (string, error) {
		_, transfer, err := svc.TransferAdmissionCredential(ctx, credentialID, sender, email, "")
		if err != nil {
			return "", err
		}
		return transfer.ID, nil
	}
	state := func(credentialID string) (status, holder string, pending int) {
		require.NoError(t, pool.QueryRow(ctx, `
			SELECT status, buyer_user_id::text,
			       (SELECT count(*) FROM admission_transfers t WHERE t.credential_id = c.id AND t.state = 'PENDING')
			FROM admission_credentials c WHERE id = $1`, credentialID).Scan(&status, &holder, &pending))
		return status, holder, pending
	}
	checkIn := func(credentialID string) {
		_, _, err := credRepo.ConsumeIssued(ctx, credentialID, time.Now().UTC(), uuid.NewString(), "gate-1", "")
		require.NoError(t, err)
	}
	// A transfer as an older version could leave it: nothing stopped a second
	// one, or one for a used pass.
	insertPending := func(credentialID, sender, recipient string) string {
		id := uuid.NewString()
		_, err := pool.Exec(ctx, `
			INSERT INTO admission_transfers (id, credential_id, sender_user_id, recipient_user_id, recipient_email, state)
			VALUES ($1, $2, $3, $4, 'x@example.com', 'PENDING')`, id, credentialID, sender, recipient)
		require.NoError(t, err)
		return id
	}

	// behindLock locks the pass, starts the calls, waits until all of them are
	// waiting on the database, then runs meanwhile and releases the lock. The
	// calls have therefore read the pass before meanwhile changed it.
	behindLock := func(t *testing.T, credentialID string, meanwhile func(tx pgx.Tx), calls ...func() error) []error {
		t.Helper()
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, `SELECT 1 FROM admission_credentials WHERE id = $1 FOR UPDATE`, credentialID)
		require.NoError(t, err)

		errs := make([]error, len(calls))
		var wg sync.WaitGroup
		for i, call := range calls {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = call()
			}()
		}
		require.Eventually(t, func() bool {
			var waiting int
			err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
			return err == nil && waiting == len(calls)
		}, 10*time.Second, 10*time.Millisecond)
		if meanwhile != nil {
			meanwhile(tx)
		}
		require.NoError(t, tx.Commit(ctx))
		wg.Wait()
		return errs
	}
	useIn := func(credentialID string) func(tx pgx.Tx) {
		return func(tx pgx.Tx) {
			_, err := tx.Exec(ctx,
				`UPDATE admission_credentials SET status = 'USED', used_at = now() WHERE id = $1`, credentialID)
			require.NoError(t, err)
		}
	}
	succeeded := func(errs []error) (n int) {
		for _, err := range errs {
			if err == nil {
				n++
			}
		}
		return n
	}

	t.Run("a pass waiting to be accepted cannot be sent again", func(t *testing.T) {
		cred, buyer := pass()
		_, err := send(buyer, cred, "friend@example.com")
		require.NoError(t, err)
		_, err = send(buyer, cred, "other@example.com")
		require.Error(t, err)
		_, _, pending := state(cred)
		assert.Equal(t, 1, pending)
	})

	t.Run("a used pass cannot be sent", func(t *testing.T) {
		cred, buyer := pass()
		checkIn(cred)
		_, err := send(buyer, cred, "friend@example.com")
		require.Error(t, err)
		_, _, pending := state(cred)
		assert.Zero(t, pending)
	})

	t.Run("of two sends at the same moment one succeeds", func(t *testing.T) {
		cred, buyer := pass()
		errs := behindLock(t, cred, nil,
			func() error { _, err := send(buyer, cred, "friend@example.com"); return err },
			func() error { _, err := send(buyer, cred, "other@example.com"); return err })
		assert.Equal(t, 1, succeeded(errs), "%v", errs)
		_, _, pending := state(cred)
		assert.Equal(t, 1, pending)
	})

	t.Run("a send that a check-in overtakes is refused", func(t *testing.T) {
		cred, buyer := pass()
		errs := behindLock(t, cred, useIn(cred),
			func() error { _, err := send(buyer, cred, "friend@example.com"); return err })
		assert.Error(t, errs[0])
		_, _, pending := state(cred)
		assert.Zero(t, pending)
	})

	t.Run("a check-in ends a transfer that was still waiting", func(t *testing.T) {
		cred, buyer := pass()
		transferID, err := send(buyer, cred, "friend@example.com")
		require.NoError(t, err)
		checkIn(cred)
		_, err = svc.AcceptTransfer(ctx, transferID, friend)
		require.Error(t, err)
		status, holder, pending := state(cred)
		assert.Equal(t, "USED", status)
		assert.Equal(t, buyer, holder)
		assert.Zero(t, pending)
	})

	t.Run("accepting cannot move a pass that has since been used", func(t *testing.T) {
		cred, buyer := pass()
		checkIn(cred)
		transferID := insertPending(cred, buyer, friend)
		_, err := svc.AcceptTransfer(ctx, transferID, friend)
		require.Error(t, err)
		status, holder, _ := state(cred)
		assert.Equal(t, "USED", status)
		assert.Equal(t, buyer, holder)
	})

	t.Run("an accept that a check-in overtakes is refused", func(t *testing.T) {
		cred, buyer := pass()
		transferID, err := send(buyer, cred, "friend@example.com")
		require.NoError(t, err)
		errs := behindLock(t, cred, useIn(cred),
			func() error { _, err := svc.AcceptTransfer(ctx, transferID, friend); return err })
		assert.Error(t, errs[0])
		_, holder, _ := state(cred)
		assert.Equal(t, buyer, holder)
	})

	t.Run("of two transfers left pending only one can ever be accepted", func(t *testing.T) {
		cred, buyer := pass()
		first, second := insertPending(cred, buyer, friend), insertPending(cred, buyer, other)
		errs := behindLock(t, cred, nil,
			func() error { _, err := svc.AcceptTransfer(ctx, first, friend); return err },
			func() error { _, err := svc.AcceptTransfer(ctx, second, other); return err })
		assert.Equal(t, 1, succeeded(errs), "%v", errs)
		_, holder, pending := state(cred)
		assert.Zero(t, pending)

		// Sent back to the first buyer, the leftover must stay dead.
		back := insertPending(cred, holder, buyer)
		_, err := svc.AcceptTransfer(ctx, back, buyer)
		require.NoError(t, err)
		leftover, recipient := second, other
		if holder == other {
			leftover, recipient = first, friend
		}
		_, err = svc.AcceptTransfer(ctx, leftover, recipient)
		require.Error(t, err)
		_, holder, _ = state(cred)
		assert.Equal(t, buyer, holder)
	})

	t.Run("a buyer who sent every pass issued so far still learns how many were issued", func(t *testing.T) {
		buyer, ticket, orderID := uuid.NewString(), uuid.NewString(), uuid.NewString()
		require.NoError(t, issuer.OnOrderCompleted(ctx, kafka.OrderCompletedData{
			OrderID: orderID, UserID: buyer, TicketID: ticket, Quantity: 2,
		}))
		// The second pass of the order has not been issued yet.
		_, err := pool.Exec(ctx,
			`DELETE FROM admission_credentials WHERE id =
			 (SELECT id FROM admission_credentials WHERE order_id = $1 ORDER BY issuance_key DESC LIMIT 1)`, orderID)
		require.NoError(t, err)
		resolver := &gqlgraph.Resolver{Svc: svc}
		list := func(userID string) *gqlgraph.HeldAdmissionPasses {
			held, err := resolver.Query().AdmissionPasses(contextWithUserID(userID), ticket, &orderID)
			require.NoError(t, err)
			return held
		}
		held := list(buyer)
		require.Len(t, held.Passes, 1)
		transferID, err := send(buyer, held.Passes[0].Pass.ID, "friend@example.com")
		require.NoError(t, err)
		_, err = svc.AcceptTransfer(ctx, transferID, friend)
		require.NoError(t, err)

		after := list(buyer)
		assert.True(t, after.NotHeld)
		assert.Equal(t, 1, after.IssuedCount)
		assert.Zero(t, list(uuid.NewString()).IssuedCount, "a stranger learns nothing")
	})
}
