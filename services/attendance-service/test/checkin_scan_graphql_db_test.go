package test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/acme/attendance-service/internal/authz"
	gqlgraph "github.com/acme/attendance-service/internal/graphql"
	"github.com/acme/attendance-service/internal/migrations"
	"github.com/acme/attendance-service/internal/qr"
	"github.com/acme/attendance-service/internal/repository"
	pgrepo "github.com/acme/attendance-service/internal/repository/postgres"
	"github.com/acme/attendance-service/internal/service"
)

// The scanner's mutation against real Postgres: the station's event is checked
// in the same operation that consumes the pass, so a ticket for another event
// stays unused, and one pass is admitted exactly once.
func TestGraphQL_CheckInScan_Postgres(t *testing.T) {
	ctx := context.Background()

	account, owner, stranger := uuid.NewString(), uuid.NewString(), uuid.NewString()
	stationEvent, otherEvent, qrOffEvent := uuid.NewString(), uuid.NewString(), uuid.NewString()
	manualOffEvent := uuid.NewString()

	pg, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("attendance_checkin_scan"), tcpostgres.WithUsername("attendance_user"),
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
	owners := eventOwners{}

	event := func(eventID string, requireQR, manualOverride bool) {
		owners[eventID] = service.TicketOwner{UserID: uuid.NewString(), AccountID: account}
		require.NoError(t, policyRepo.Upsert(ctx, &repository.AttendancePolicy{
			ID: uuid.NewString(), EventID: eventID, OrganizerID: account,
			RequireQRForEntry: requireQR, AllowManualOverride: manualOverride,
		}))
	}
	event(stationEvent, true, true)
	event(otherEvent, true, true)
	event(qrOffEvent, false, true)

	event(manualOffEvent, true, false)

	// pass seeds one unused credential and returns its id and QR token.
	pass := func(eventID, buyer string) (string, string) {
		credID := uuid.NewString()
		require.NoError(t, credRepo.Create(ctx, &repository.AdmissionCredential{
			ID: credID, TicketID: eventID, OrderID: uuid.NewString(), BuyerUserID: &buyer, EventID: eventID,
			TokenVersion: 1, TokenID: uuid.NewString(), IssuanceKey: credID,
			Status: repository.CredentialStatusIssued, IssuedAt: time.Now().UTC(),
		}))
		token, err := gen.Generate(qr.Claims{V: 1, CredentialID: credID, TicketID: eventID, EventID: eventID,
			TokenVersion: 1, IssuedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)})
		require.NoError(t, err)
		return credID, token
	}

	accounts := &fakeAccounts{members: map[string]fakeMember{owner: {accountID: account, role: "OWNER"}}}
	access := service.NewOrganizerAccess(authz.New(authz.ModeOn, accounts, zap.NewNop()), authz.ModeOn,
		owners, tokenEvents{}, nil, nil, zap.NewNop())
	resolver := &gqlgraph.Resolver{
		Svc:     service.NewAttendanceService(credRepo, policyRepo, scanRepo),
		ScanSvc: service.NewScanService(credRepo, scanRepo, gen, zap.NewNop()),
		Access:  access,
	}
	mutation := resolver.Mutation()
	// The refusals below are answered as data, so only the log records them.
	refusals, logs := observer.New(zap.WarnLevel)
	resolver.Access = service.NewOrganizerAccess(authz.New(authz.ModeOn, accounts, zap.NewNop()), authz.ModeOn,
		owners, tokenEvents{}, nil, nil, zap.New(refusals))

	as := func(userID string) context.Context {
		req := httptest.NewRequest(http.MethodPost, "/graphql", nil)
		req.Header.Set("X-User-Id", userID)
		req.Header.Set("X-Organizer-Account", account)
		return gqlgraph.WithHTTPRequest(context.Background(), req)
	}
	scan := func(userID, token, eventID string) (*gqlgraph.ScanCheckInResult, error) {
		return mutation.CheckInScan(as(userID), gqlgraph.CheckInScanInput{Token: token, EventID: eventID, DeviceID: "gate-1"})
	}
	outcome := func(token, eventID string) gqlgraph.ScanCheckInOutcome {
		res, err := scan(owner, token, eventID)
		require.NoError(t, err)
		return res.Outcome
	}
	status := func(credID string) (got string) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM admission_credentials WHERE id = $1`, credID).Scan(&got))
		return got
	}
	scanRows := func(credID string) (n int) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM scan_events WHERE credential_id = $1`, credID).Scan(&n))
		return n
	}

	t.Run("a ticket for another event is refused, stays unused and is admitted at its own event", func(t *testing.T) {
		credID, token := pass(otherEvent, uuid.NewString())
		for range 2 {
			res, err := scan(owner, token, stationEvent)
			require.NoError(t, err)
			assert.Equal(t, gqlgraph.ScanCheckInOutcomeWrongEvent, res.Outcome)
			assert.Nil(t, res.CredentialID, "nothing about the other event's pass is disclosed")
		}
		assert.Equal(t, "ISSUED", status(credID))
		assert.Zero(t, scanRows(credID))

		assert.Equal(t, gqlgraph.ScanCheckInOutcomeValid, outcome(token, otherEvent))
		assert.Equal(t, gqlgraph.ScanCheckInOutcomeAlreadyUsed, outcome(token, otherEvent))
		assert.Equal(t, "USED", status(credID))
	})

	t.Run("simultaneous scans admit once", func(t *testing.T) {
		_, token := pass(stationEvent, uuid.NewString())
		const scans = 10
		results := make([]gqlgraph.ScanCheckInOutcome, scans)
		var wg sync.WaitGroup
		for i := range scans {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := scan(owner, token, stationEvent)
				if assert.NoError(t, err) {
					results[i] = res.Outcome
				}
			}()
		}
		wg.Wait()
		admitted := 0
		for _, got := range results {
			if got == gqlgraph.ScanCheckInOutcomeValid {
				admitted++
				continue
			}
			assert.Equal(t, gqlgraph.ScanCheckInOutcomeAlreadyUsed, got)
		}
		assert.Equal(t, 1, admitted)
	})

	t.Run("the station event may be spelled in upper case", func(t *testing.T) {
		_, token := pass(stationEvent, uuid.NewString())
		assert.Equal(t, gqlgraph.ScanCheckInOutcomeValid, outcome(token, strings.ToUpper(stationEvent)))
	})

	t.Run("a caller outside the account is refused and the pass stays unused", func(t *testing.T) {
		credID, token := pass(stationEvent, uuid.NewString())
		res, err := scan(stranger, token, stationEvent)
		require.NoError(t, err)
		assert.Equal(t, gqlgraph.ScanCheckInOutcomeForbidden, res.Outcome)
		assert.Nil(t, res.CredentialID)
		assert.Equal(t, "ISSUED", status(credID))
		logged := logs.FilterMessageSnippet("check-in refused").TakeAll()
		require.Len(t, logged, 1)
		assert.Equal(t, stranger, logged[0].ContextMap()["userId"])
		assert.Equal(t, stationEvent, logged[0].ContextMap()["eventId"])
	})

	t.Run("an event without QR entry consumes nothing", func(t *testing.T) {
		credID, token := pass(qrOffEvent, uuid.NewString())
		assert.Equal(t, gqlgraph.ScanCheckInOutcomePolicyBlock, outcome(token, qrOffEvent))
		assert.Equal(t, "ISSUED", status(credID))
	})

	// The old scanner sent only an event id taken from the token, so this call
	// cannot prove which station is asking and must not consume anything.
	t.Run("recordCheckin no longer accepts a QR scan", func(t *testing.T) {
		credID, _ := pass(otherEvent, uuid.NewString())
		_, err := mutation.RecordCheckin(as(owner), gqlgraph.RecordCheckinInput{
			TicketID: otherEvent, Source: gqlgraph.CheckinSourceQRScan,
		})
		require.ErrorContains(t, err, "checkInScan")
		assert.Equal(t, "ISSUED", status(credID))
	})

	t.Run("email check-in ignores a buyer's pass for another event", func(t *testing.T) {
		buyer := uuid.NewString()
		credID, _ := pass(otherEvent, buyer)
		_, err := mutation.RecordCheckinByUserID(as(owner), gqlgraph.RecordCheckinByUserIDInput{
			EventID: stationEvent, UserID: buyer,
		})
		require.ErrorContains(t, err, "check-in failed: not_found")
		assert.Equal(t, "ISSUED", status(credID))
	})

	t.Run("a permission check that cannot be made is an error, not a refusal", func(t *testing.T) {
		buyer := uuid.NewString()
		credID, token := pass(stationEvent, buyer)
		down := &gqlgraph.Resolver{Svc: resolver.Svc, ScanSvc: resolver.ScanSvc,
			Access: service.NewOrganizerAccess(authz.New(authz.ModeOn, nil, zap.NewNop()), authz.ModeOn,
				owners, tokenEvents{}, nil, nil, zap.NewNop())}

		res, err := down.Mutation().CheckInByUserID(as(owner),
			gqlgraph.RecordCheckinByUserIDInput{EventID: stationEvent, UserID: buyer})
		require.ErrorContains(t, err, "unavailable")
		assert.Nil(t, res)
		res, err = down.Mutation().CheckInScan(as(owner),
			gqlgraph.CheckInScanInput{Token: token, EventID: stationEvent, DeviceID: "gate-1"})
		require.ErrorContains(t, err, "unavailable")
		assert.Nil(t, res)
		assert.Equal(t, "ISSUED", status(credID))
	})

	t.Run("refusals are readable through the Helm router configuration", func(t *testing.T) {
		router := startHelmRouter(ctx, t, resolver)
		const byUserID = `mutation($input: RecordCheckinByUserIdInput!) { checkInByUserId(input: $input) { outcome } }`
		byBuyer := func(userID, eventID, buyer string) string {
			return askRouter(ctx, t, router, userID, account, byUserID,
				map[string]string{"eventId": eventID, "userId": buyer}).outcome(t, "checkInByUserId")
		}

		buyer := uuid.NewString()
		credID, token := pass(stationEvent, buyer)
		assert.Equal(t, "FORBIDDEN", byBuyer(stranger, stationEvent, buyer))
		// The same answer whether or not the buyer holds a pass.
		assert.Equal(t, "FORBIDDEN", byBuyer(stranger, stationEvent, uuid.Nil.String()))
		assert.Equal(t, "FORBIDDEN", askRouter(ctx, t, router, stranger, account,
			`mutation($input: CheckInScanInput!) { checkInScan(input: $input) { outcome } }`,
			map[string]string{"eventId": stationEvent, "token": token, "deviceId": "gate-1"}).outcome(t, "checkInScan"))
		assert.Equal(t, "ISSUED", status(credID))

		assert.Equal(t, "VALID", byBuyer(owner, stationEvent, buyer))
		assert.Equal(t, "USED", status(credID))
		assert.Equal(t, "ALREADY_USED", byBuyer(owner, stationEvent, buyer))
		assert.Equal(t, "NOT_FOUND", byBuyer(owner, stationEvent, uuid.Nil.String()))

		revokedBuyer := uuid.NewString()
		revoked, _ := pass(stationEvent, revokedBuyer)
		_, err := pool.Exec(ctx, `UPDATE admission_credentials SET status = 'REVOKED' WHERE id = $1`, revoked)
		require.NoError(t, err)
		assert.Equal(t, "REVOKED", byBuyer(owner, stationEvent, revokedBuyer))

		blockedBuyer := uuid.NewString()
		blocked, _ := pass(manualOffEvent, blockedBuyer)
		assert.Equal(t, "POLICY_BLOCK", byBuyer(owner, manualOffEvent, blockedBuyer))
		assert.Equal(t, "ISSUED", status(blocked))

		// An old scanner keeps the old mutation. It gets an error it cannot read,
		// and never an admission.
		old := askRouter(ctx, t, router, owner, account,
			`mutation($input: RecordCheckinByUserIdInput!) { recordCheckinByUserId(input: $input) { eventId } }`,
			map[string]string{"eventId": stationEvent, "userId": buyer})
		assert.Nil(t, old.Data["recordCheckinByUserId"])
		require.Len(t, old.Errors, 1)
		assert.Equal(t, "Subgraph errors redacted", old.Errors[0].Message)
	})
}
