package test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"go.uber.org/zap"

	"github.com/acme/attendance-service/internal/authz"
	gqlgraph "github.com/acme/attendance-service/internal/graphql"
	"github.com/acme/attendance-service/internal/handler"
	"github.com/acme/attendance-service/internal/kafka"
	"github.com/acme/attendance-service/internal/middleware"
	"github.com/acme/attendance-service/internal/migrations"
	"github.com/acme/attendance-service/internal/qr"
	"github.com/acme/attendance-service/internal/repository"
	pgrepo "github.com/acme/attendance-service/internal/repository/postgres"
	"github.com/acme/attendance-service/internal/service"
)

// A check-in made for a person and an accept that moves their pass, at the same
// moment: whichever gets the pass row first wins, and the other is refused. A
// revocation that gets there first is answered and recorded as one. Real
// Postgres, with both sides queued on the row lock in a known order.
func TestManualCheckInDuringAccept_Postgres(t *testing.T) {
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("attendance_checkin_accept"), tcpostgres.WithUsername("attendance_user"),
		tcpostgres.WithPassword("attendance_pass"), tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(ctx) })
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	require.NoError(t, migrations.Run(dsn, zap.NewNop()))
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	credRepo, policyRepo, scanRepo := pgrepo.NewCredentialRepo(pool), pgrepo.NewPolicyRepo(pool), pgrepo.NewScanRepo(pool)
	gen := qr.NewGenerator(checkInSigningKey)
	issuer := service.NewIssuanceService(credRepo, gen, 0, zap.NewNop())
	friend, owner, account := uuid.NewString(), uuid.NewString(), uuid.NewString()
	owners := eventOwners{}
	accounts := &fakeAccounts{members: map[string]fakeMember{owner: {accountID: account, role: "OWNER"}}}
	access := service.NewOrganizerAccess(authz.New(authz.ModeOn, accounts, zap.NewNop()), authz.ModeOn,
		owners, tokenEvents{}, nil, nil, zap.NewNop())
	svc := service.NewAttendanceServiceWithLookups(credRepo, policyRepo, scanRepo, nil,
		emailDirectory{"friend@example.com": friend})
	scanSvc := service.NewScanService(credRepo, scanRepo, gen, zap.NewNop())
	resolver := &gqlgraph.Resolver{Svc: svc, ScanSvc: scanSvc, Access: access}
	rest := handler.NewScanHandler(scanSvc, svc, zap.NewNop()).WithAccess(access)

	staff := func() *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/graphql", nil)
		req.Header.Set("X-User-Id", owner)
		req.Header.Set("X-Organizer-Account", account)
		return req
	}
	asStaff := func() context.Context { return gqlgraph.WithHTTPRequest(context.Background(), staff()) }

	// The entry points that admit a named person, each answering with its refusal.
	paths := []struct {
		name    string
		checkIn func(eventID, userID string) error
	}{
		{"checkInByUserId", func(eventID, userID string) error {
			res, err := resolver.Mutation().CheckInByUserID(asStaff(),
				gqlgraph.RecordCheckinByUserIDInput{EventID: eventID, UserID: userID})
			if err != nil || res.Outcome == gqlgraph.ScanCheckInOutcomeValid {
				return err
			}
			return fmt.Errorf("refused: %s", res.Outcome)
		}},
		{"recordCheckinByUserId", func(eventID, userID string) error {
			_, err := resolver.Mutation().RecordCheckinByUserID(asStaff(),
				gqlgraph.RecordCheckinByUserIDInput{EventID: eventID, UserID: userID})
			return err
		}},
		{"recordCheckin", func(eventID, _ string) error {
			_, err := resolver.Mutation().RecordCheckin(asStaff(),
				gqlgraph.RecordCheckinInput{TicketID: eventID, Source: gqlgraph.CheckinSourceManualOverride})
			return err
		}},
		{"REST check-in-user", func(eventID, userID string) error {
			req := httptest.NewRequest(http.MethodPost, "/api/attendance/scan/check-in-user", strings.NewReader(
				fmt.Sprintf(`{"eventId":%q,"buyerUserId":%q,"deviceId":"gate-1"}`, eventID, userID)))
			req.Header = staff().Header
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(req, rec)
			c.Set(middleware.ContextKeyUserID, owner)
			if err := rest.CheckInByBuyer(c); err != nil {
				return err
			}
			if strings.Contains(rec.Body.String(), `"result":"valid"`) {
				return nil
			}
			return fmt.Errorf("refused: %s", rec.Body.String())
		}},
	}

	// order issues quantity passes for a new event that allows manual check-in.
	order := func(t *testing.T, quantity int) (eventID, buyer string) {
		t.Helper()
		eventID, buyer = uuid.NewString(), uuid.NewString()
		owners[eventID] = service.TicketOwner{UserID: uuid.NewString(), AccountID: account}
		require.NoError(t, policyRepo.Upsert(ctx, &repository.AttendancePolicy{
			ID: uuid.NewString(), EventID: eventID, OrganizerID: account, AllowManualOverride: true,
		}))
		require.NoError(t, issuer.OnOrderCompleted(ctx, kafka.OrderCompletedData{
			OrderID: uuid.NewString(), UserID: buyer, TicketID: eventID, Quantity: quantity,
		}))
		return eventID, buyer
	}
	// sendNewest sends the pass a manual check-in of the buyer would pick.
	sendNewest := func(t *testing.T, eventID, buyer string) (credentialID, transferID string) {
		t.Helper()
		cred, err := credRepo.FindByTicketAndBuyer(ctx, eventID, buyer)
		require.NoError(t, err)
		_, transfer, err := svc.TransferAdmissionCredential(ctx, cred.ID, buyer, "friend@example.com", "")
		require.NoError(t, err)
		return cred.ID, transfer.ID
	}
	state := func(t *testing.T, credentialID string) (status, holder string) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `SELECT status, buyer_user_id::text FROM admission_credentials WHERE id = $1`,
			credentialID).Scan(&status, &holder))
		return status, holder
	}
	// queued holds the pass row, starts first and then second, each only once the
	// one before is waiting on the database, and releases the row.
	queued := func(t *testing.T, credentialID string, first, second func() error) (error, error) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, `SELECT 1 FROM admission_credentials WHERE id = $1 FOR UPDATE`, credentialID)
		require.NoError(t, err)

		var done [2]chan error
		for i, call := range []func() error{first, second} {
			done[i] = make(chan error, 1)
			go func() { done[i] <- call() }()
			require.Eventually(t, func() bool {
				var waiting int
				err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
				return err == nil && waiting == i+1
			}, 10*time.Second, 10*time.Millisecond)
		}
		require.NoError(t, tx.Commit(ctx))
		return <-done[0], <-done[1]
	}
	accept := func(transferID string) func() error {
		return func() error { _, err := svc.AcceptTransfer(ctx, transferID, friend); return err }
	}
	// revoke changes the stored row only: no request on this service revokes.
	revoke := func(credentialID string) func() error {
		return func() error {
			_, err := pool.Exec(ctx, `UPDATE admission_credentials SET status = 'REVOKED', revoked_at = now()
				WHERE id = $1`, credentialID)
			return err
		}
	}
	// recorded lists how each scan of the pass was written down.
	recorded := func(t *testing.T, credentialID string) []string {
		t.Helper()
		var scans []string
		require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(mode || ' ' || result) FROM scan_events
			WHERE credential_id = $1`, credentialID).Scan(&scans))
		return scans
	}

	for _, path := range paths {
		t.Run(path.name+": an accept that goes first leaves the pass unused for the recipient", func(t *testing.T) {
			eventID, buyer := order(t, 1)
			credentialID, transferID := sendNewest(t, eventID, buyer)

			acceptErr, checkInErr := queued(t, credentialID, accept(transferID),
				func() error { return path.checkIn(eventID, buyer) })

			require.NoError(t, acceptErr)
			require.Error(t, checkInErr)
			assert.Contains(t, strings.ToLower(checkInErr.Error()), "pass_moved")
			status, holder := state(t, credentialID)
			assert.Equal(t, "ISSUED", status)
			assert.Equal(t, friend, holder)

			// The recipient's code still admits them.
			cred, err := credRepo.FindByID(ctx, credentialID)
			require.NoError(t, err)
			require.NotNil(t, cred.QRToken)
			scanned, err := scanSvc.CheckIn(ctx, *cred.QRToken, eventID, owner, "gate-1", nil)
			require.NoError(t, err)
			assert.Equal(t, service.ScanResultValid, scanned.Result)
		})

		t.Run(path.name+": a check-in that goes first stops the accept", func(t *testing.T) {
			eventID, buyer := order(t, 1)
			credentialID, transferID := sendNewest(t, eventID, buyer)

			checkInErr, acceptErr := queued(t, credentialID,
				func() error { return path.checkIn(eventID, buyer) }, accept(transferID))

			require.NoError(t, checkInErr)
			require.Error(t, acceptErr)
			status, holder := state(t, credentialID)
			assert.Equal(t, "USED", status)
			assert.Equal(t, buyer, holder)
		})

		t.Run(path.name+": a revocation that goes first is answered as one", func(t *testing.T) {
			eventID, buyer := order(t, 1)
			cred, err := credRepo.FindByTicketAndBuyer(ctx, eventID, buyer)
			require.NoError(t, err)

			revokeErr, checkInErr := queued(t, cred.ID, revoke(cred.ID),
				func() error { return path.checkIn(eventID, buyer) })

			require.NoError(t, revokeErr)
			require.Error(t, checkInErr)
			assert.Contains(t, strings.ToLower(checkInErr.Error()), "revoked")
			assert.Equal(t, []string{"MANUAL DENIED"}, recorded(t, cred.ID))
		})
	}

	t.Run("QR scan: a revocation that goes first is answered as one", func(t *testing.T) {
		eventID, buyer := order(t, 1)
		cred, err := credRepo.FindByTicketAndBuyer(ctx, eventID, buyer)
		require.NoError(t, err)
		require.NotNil(t, cred.QRToken)

		var scanned *service.ScanOutcome
		revokeErr, scanErr := queued(t, cred.ID, revoke(cred.ID), func() error {
			var err error
			scanned, err = scanSvc.CheckIn(ctx, *cred.QRToken, eventID, owner, "gate-1", nil)
			return err
		})

		require.NoError(t, revokeErr)
		require.NoError(t, scanErr)
		assert.Equal(t, service.ScanResultRevoked, scanned.Result)
		assert.Equal(t, []string{"QR DENIED"}, recorded(t, cred.ID))
	})

	t.Run("the buyer's other pass is left alone, and asking again admits them on it", func(t *testing.T) {
		eventID, buyer := order(t, 2)
		moved, transferID := sendNewest(t, eventID, buyer)
		var other string
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT id FROM admission_credentials WHERE event_id = $1 AND id <> $2`, eventID, moved).Scan(&other))
		checkIn := paths[0].checkIn

		acceptErr, checkInErr := queued(t, moved, accept(transferID), func() error { return checkIn(eventID, buyer) })
		require.NoError(t, acceptErr)
		require.Error(t, checkInErr)
		status, _ := state(t, other)
		assert.Equal(t, "ISSUED", status)

		require.NoError(t, checkIn(eventID, buyer))
		status, _ = state(t, other)
		assert.Equal(t, "USED", status)
		status, _ = state(t, moved)
		assert.Equal(t, "ISSUED", status)
	})

	// recordCheckin names a ticket, reads its pass, and only then authorizes and
	// uses it. An accept that lands in between must not send it to another pass.
	t.Run("recordCheckin: an accept after its first read leaves every pass unused", func(t *testing.T) {
		eventID, buyer := order(t, 2)
		moved, transferID := sendNewest(t, eventID, buyer)
		var other string
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT id FROM admission_credentials WHERE event_id = $1 AND id <> $2`, eventID, moved).Scan(&other))
		between := &afterFirstRead{AttendanceService: svc, run: accept(transferID)}
		racing := &gqlgraph.Resolver{Svc: between, ScanSvc: scanSvc, Access: access}

		_, err := racing.Mutation().RecordCheckin(asStaff(),
			gqlgraph.RecordCheckinInput{TicketID: eventID, Source: gqlgraph.CheckinSourceManualOverride})

		require.True(t, between.ran, "the accept must have landed during the call")
		require.NoError(t, between.err)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pass_moved")
		status, holder := state(t, moved)
		assert.Equal(t, "ISSUED", status)
		assert.Equal(t, friend, holder)
		status, holder = state(t, other)
		assert.Equal(t, "ISSUED", status)
		assert.Equal(t, buyer, holder)
	})

	t.Run("recordCheckin: a pass with no recorded buyer is not used", func(t *testing.T) {
		eventID, _ := order(t, 1)
		var credentialID string
		require.NoError(t, pool.QueryRow(ctx, `UPDATE admission_credentials SET buyer_user_id = NULL
			WHERE event_id = $1 RETURNING id`, eventID).Scan(&credentialID))

		err := paths[2].checkIn(eventID, "")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "not_found")
		var status string
		require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM admission_credentials WHERE id = $1`,
			credentialID).Scan(&status))
		assert.Equal(t, "ISSUED", status)
	})

	// The database matches a UUID in either case, so the check under the lock
	// must too.
	for _, path := range paths {
		if path.name == "recordCheckin" {
			continue // names no user
		}
		t.Run(path.name+": an upper-case user ID admits like the lower-case one", func(t *testing.T) {
			eventID, buyer := order(t, 1)
			cred, err := credRepo.FindByTicketAndBuyer(ctx, eventID, buyer)
			require.NoError(t, err)

			require.NoError(t, path.checkIn(eventID, strings.ToUpper(buyer)))

			status, holder := state(t, cred.ID)
			assert.Equal(t, "USED", status)
			assert.Equal(t, buyer, holder)
		})
	}
}

// afterFirstRead runs a step once, at the policy lookup: after recordCheckin has
// read its pass and before it uses one.
type afterFirstRead struct {
	service.AttendanceService
	run func() error
	ran bool
	err error
}

func (a *afterFirstRead) GetAttendancePolicy(ctx context.Context, eventID string) (*repository.AttendancePolicy, error) {
	if !a.ran {
		a.ran, a.err = true, a.run()
	}
	return a.AttendanceService.GetAttendancePolicy(ctx, eventID)
}
