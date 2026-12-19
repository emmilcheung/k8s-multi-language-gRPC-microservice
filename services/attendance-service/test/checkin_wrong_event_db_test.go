package test

import (
	"context"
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
	"github.com/acme/attendance-service/internal/handler"
	"github.com/acme/attendance-service/internal/middleware"
	"github.com/acme/attendance-service/internal/migrations"
	"github.com/acme/attendance-service/internal/qr"
	"github.com/acme/attendance-service/internal/repository"
	pgrepo "github.com/acme/attendance-service/internal/repository/postgres"
	"github.com/acme/attendance-service/internal/service"
)

// A scanner authorized for event A who presents a valid QR for event B (another
// account, or another event of the same account) must learn nothing about B and
// must not change any state: no scan row, no consumed credential, on every
// repeat. Runs against real Postgres and the production handler/service/repos.
func TestCheckIn_WrongEventQR_LeaksNothingAndWritesNothing_Postgres(t *testing.T) {
	ctx := context.Background()

	acctA, acctB := uuid.NewString(), uuid.NewString()
	ownerA, doorA := uuid.NewString(), uuid.NewString()
	evA, evA2, evB := uuid.NewString(), uuid.NewString(), uuid.NewString()

	pg, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("attendance_wrong_event"), tcpostgres.WithUsername("attendance_user"),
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
	tokens, credIDs := map[string]string{}, map[string]string{}
	seed := func(eventID, account string) {
		owners[eventID] = service.TicketOwner{UserID: uuid.NewString(), AccountID: account}
		credID := uuid.NewString()
		credIDs[eventID] = credID
		require.NoError(t, credRepo.Create(ctx, &repository.AdmissionCredential{
			ID: credID, TicketID: eventID, OrderID: uuid.NewString(), EventID: eventID, TokenVersion: 1,
			TokenID: uuid.NewString(), IssuanceKey: credID, Status: repository.CredentialStatusIssued, IssuedAt: time.Now().UTC(),
		}))
		require.NoError(t, policyRepo.Upsert(ctx, &repository.AttendancePolicy{
			ID: uuid.NewString(), EventID: eventID, OrganizerID: account, RequireQRForEntry: true,
		}))
		tok, err := gen.Generate(qr.Claims{V: 1, CredentialID: credID, TicketID: eventID, EventID: eventID, TokenVersion: 1,
			IssuedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)})
		require.NoError(t, err)
		tokens[eventID] = tok
	}
	seed(evA, acctA)
	seed(evA2, acctA)
	seed(evB, acctB)

	accounts := &fakeAccounts{members: map[string]fakeMember{
		ownerA: {accountID: acctA, role: "OWNER"},
		doorA:  {accountID: acctA, role: "DOOR_STAFF", events: []string{evA}},
	}}
	client := authz.New(authz.ModeOn, accounts, zap.NewNop())
	access := service.NewOrganizerAccess(client, authz.ModeOn, owners, tokenEvents{}, nil, nil, zap.NewNop())
	scanHandler := handler.NewScanHandler(
		service.NewScanService(credRepo, scanRepo, gen, zap.NewNop()),
		service.NewAttendanceService(credRepo, policyRepo, scanRepo), zap.NewNop(),
	).WithAccess(access)

	post := func(h func(echo.Context) error, path, user, account, token, eventID string) *httptest.ResponseRecorder {
		body := `{"token":"` + token + `","eventId":"` + eventID + `","deviceId":"gate-1"}`
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Organizer-Account", account)
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(req, rec)
		c.Set(middleware.ContextKeyUserID, user)
		_ = h(c)
		return rec
	}
	count := func(q string, args ...any) int {
		var n int
		require.NoError(t, pool.QueryRow(ctx, q, args...).Scan(&n))
		return n
	}
	snapshot := func() (scans, used int, bStatus, a2Status string) {
		scans = count(`SELECT COUNT(*) FROM scan_events`)
		used = count(`SELECT COUNT(*) FROM admission_credentials WHERE status <> 'ISSUED'`)
		require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM admission_credentials WHERE id = $1`, credIDs[evB]).Scan(&bStatus))
		require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM admission_credentials WHERE id = $1`, credIDs[evA2]).Scan(&a2Status))
		return
	}

	type actor struct{ name, user string }
	for _, a := range []actor{{"account A owner", ownerA}, {"account A scoped door staff", doorA}} {
		for _, ep := range []struct {
			name string
			call func(echo.Context) error
			path string
		}{
			{"check-in", scanHandler.CheckIn, "/api/attendance/scan/check-in"},
			{"validate", scanHandler.ValidateToken, "/api/attendance/scan/validate"},
		} {
			// B is another account; A2 is another event of the same account.
			for _, foreign := range []string{evB, evA2} {
				t.Run(a.name+"/"+ep.name+"/"+map[string]string{evB: "other account", evA2: "same account other event"}[foreign], func(t *testing.T) {
					for attempt := 1; attempt <= 3; attempt++ {
						rec := post(ep.call, ep.path, a.user, acctA, tokens[foreign], evA)
						require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
						body := rec.Body.String()
						assert.Contains(t, body, `"result":"wrong_event"`, "attempt %d", attempt)
						for _, secret := range []string{credIDs[foreign], foreign, acctB} {
							assert.NotContains(t, body, secret, "response must not disclose the other event's identifiers (attempt %d)", attempt)
						}
						scans, used, bStatus, a2Status := snapshot()
						assert.Zero(t, scans, "no scan row of any kind (attempt %d)", attempt)
						assert.Zero(t, used, "no credential consumed or mutated (attempt %d)", attempt)
						assert.Equal(t, "ISSUED", bStatus)
						assert.Equal(t, "ISSUED", a2Status)
					}
				})
			}
		}
	}

	t.Run("a QR for the authorized event is still admitted and the repeat is already_used", func(t *testing.T) {
		rec := post(scanHandler.CheckIn, "/api/attendance/scan/check-in", doorA, acctA, tokens[evA], evA)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"result":"valid"`)
		assert.Equal(t, 1, count(`SELECT COUNT(*) FROM scan_events WHERE event_id = $1 AND result = 'ADMITTED'`, evA))
		assert.Equal(t, 1, count(`SELECT COUNT(*) FROM scan_events`), "only the valid admission is recorded")
		assert.Equal(t, 1, count(`SELECT COUNT(*) FROM admission_credentials WHERE status = 'USED'`))

		rec = post(scanHandler.CheckIn, "/api/attendance/scan/check-in", doorA, acctA, tokens[evA], evA)
		assert.Contains(t, rec.Body.String(), `"result":"already_used"`)
	})

	t.Run("buyer fallback on the authorized event never touches the other event's credential", func(t *testing.T) {
		scans0, used0, _, _ := snapshot()
		body := `{"eventId":"` + evA + `","buyerUserId":"` + uuid.NewString() + `","deviceId":"gate-1"}`
		req := httptest.NewRequest(http.MethodPost, "/api/attendance/scan/check-in-user", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Organizer-Account", acctA)
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(req, rec)
		c.Set(middleware.ContextKeyUserID, ownerA)
		_ = scanHandler.CheckInByBuyer(c)
		assert.NotContains(t, rec.Body.String(), credIDs[evB])
		assert.NotContains(t, rec.Body.String(), evB)
		_, used1, bStatus, _ := snapshot()
		assert.Equal(t, used0, used1, "no credential mutated by the fallback")
		assert.Equal(t, "ISSUED", bStatus)
		assert.Equal(t, scans0+count(`SELECT COUNT(*) FROM scan_events WHERE event_id = $1 AND scanner_user_id = $2::uuid AND result <> 'ADMITTED'`, evA, ownerA),
			count(`SELECT COUNT(*) FROM scan_events`), "the fallback may only record scans for the authorized event")
		assert.Zero(t, count(`SELECT COUNT(*) FROM scan_events WHERE event_id <> $1`, evA), "no scan row for any other event")
	})
}
