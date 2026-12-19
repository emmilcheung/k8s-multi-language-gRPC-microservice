package test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	accountsv1 "github.com/org/ticketing/libs/grpc-stubs/go/accounts/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/acme/attendance-service/internal/authz"
	"github.com/acme/attendance-service/internal/handler"
	"github.com/acme/attendance-service/internal/middleware"
	"github.com/acme/attendance-service/internal/migrations"
	"github.com/acme/attendance-service/internal/qr"
	"github.com/acme/attendance-service/internal/repository"
	pgrepo "github.com/acme/attendance-service/internal/repository/postgres"
	"github.com/acme/attendance-service/internal/service"
)

// Check-in against the real accounts service. The handler, OrganizerAccess,
// authz.Client, scan service and Postgres repositories are the production
// ones; the permission answers come over gRPC from a booted user-service
// (permissions.ts, Postgres memberships) started by the vitest harness in
// user-service/src/grpc/accounts.harness.integration.spec.ts. Both databases
// are throwaway Testcontainers. ticket-service is the one simulated boundary:
// it only says which account owns each event.
//
// Opt in with ATTENDANCE_E2E_ACCOUNTS=1 (needs Docker, node and pnpm with
// user-service dependencies installed). See attendance-service/README.md.

type harnessReady struct {
	Address  string            `json:"address"`
	Accounts map[string]string `json:"accounts"`
}

type harnessMember struct {
	UserID   string   `json:"userId"`
	Role     string   `json:"role"`
	EventIDs []string `json:"eventIds,omitempty"`
}

type harnessAccount struct {
	Key     string          `json:"key"`
	Owner   string          `json:"owner"`
	Members []harnessMember `json:"members"`
}

func startAccountsHarness(t *testing.T, plan []harnessAccount) harnessReady {
	t.Helper()
	dir := t.TempDir()
	raw, err := json.Marshal(plan)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "plan.json"), raw, 0o600))

	logFile, err := os.Create(filepath.Join(dir, "harness.log"))
	require.NoError(t, err)
	cmd := exec.Command("pnpm", "exec", "vitest", "run",
		"--config", "vitest.integration.config.ts", "src/grpc/accounts.harness.integration.spec.ts")
	cmd.Dir = "../../user-service"
	cmd.Env = append(os.Environ(), "ACCOUNTS_HARNESS_DIR="+dir)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(dir, "stop"), nil, 0o600)
		select {
		case err := <-exited:
			_ = err
		case <-time.After(60 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			err := <-exited
			_ = err
		}
		_ = logFile.Close()
	})

	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(filepath.Join(dir, "ready.json")); err == nil {
			var ready harnessReady
			require.NoError(t, json.Unmarshal(b, &ready))
			return ready
		}
		select {
		case err := <-exited:
			out, _ := os.ReadFile(filepath.Join(dir, "harness.log"))
			t.Fatalf("accounts harness exited before it was ready (%v):\n%s", err, out)
		case <-time.After(250 * time.Millisecond):
		}
	}
	out, _ := os.ReadFile(filepath.Join(dir, "harness.log"))
	t.Fatalf("accounts harness not ready in time:\n%s", out)
	return harnessReady{}
}

// recordingConn captures every CheckPermission the attendance service sends
// and the real answer it receives.
type permissionCall struct {
	Request  *accountsv1.CheckPermissionRequest
	Response *accountsv1.CheckPermissionResponse
}

type permissionLog struct {
	mu    sync.Mutex
	calls []permissionCall
}

func (p *permissionLog) interceptor(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	err := invoker(ctx, method, req, reply, cc, opts...)
	if err == nil && strings.HasSuffix(method, "/CheckPermission") {
		p.mu.Lock()
		p.calls = append(p.calls, permissionCall{req.(*accountsv1.CheckPermissionRequest), reply.(*accountsv1.CheckPermissionResponse)})
		p.mu.Unlock()
	}
	return err
}

func (p *permissionLog) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *permissionLog) since(n int) []permissionCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]permissionCall(nil), p.calls[n:]...)
}

type eventOwners map[string]service.TicketOwner

func (o eventOwners) LookupTicketOwnership(_ context.Context, id string) (service.TicketOwner, error) {
	if v, ok := o[id]; ok {
		return v, nil
	}
	return service.TicketOwner{}, repository.ErrNotFound
}

func TestCheckIn_RealAccountsServiceAndPostgres(t *testing.T) {
	if os.Getenv("ATTENDANCE_E2E_ACCOUNTS") != "1" {
		t.Skip("set ATTENDANCE_E2E_ACCOUNTS=1 to run (needs Docker, node, pnpm)")
	}
	ctx := context.Background()

	ownerA, ownerB, creator := uuid.NewString(), uuid.NewString(), uuid.NewString()
	doorA, doorB, stranger := uuid.NewString(), uuid.NewString(), uuid.NewString()
	// One unused ticket per scenario, so every outcome is read off its own row.
	evAllowed, evWrongEvent, evNonMember, evCrossHeaderA, evCrossHeaderB := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	evAssignedOtherAccount := uuid.NewString()
	assignedEvents := func(ev ...string) []string { return ev }

	ready := startAccountsHarness(t, []harnessAccount{
		{Key: "A", Owner: ownerA, Members: []harnessMember{{UserID: doorA, Role: "DOOR_STAFF", EventIDs: assignedEvents(evAllowed)}}},
		{Key: "B", Owner: ownerB, Members: []harnessMember{{UserID: doorB, Role: "DOOR_STAFF", EventIDs: assignedEvents(evAssignedOtherAccount)}}},
	})
	acctA, acctB := ready.Accounts["A"], ready.Accounts["B"]
	require.NotEmpty(t, acctA)
	require.NotEmpty(t, acctB)
	require.NotEqual(t, acctA, acctB)

	pg, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("attendance_e2e"), tcpostgres.WithUsername("attendance_user"),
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
		owners[eventID] = service.TicketOwner{UserID: creator, AccountID: account}
		credID := uuid.NewString()
		credIDs[eventID], tokens[eventID] = credID, ""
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
	for _, ev := range []string{evAllowed, evWrongEvent, evNonMember, evCrossHeaderA, evCrossHeaderB} {
		seed(ev, acctA)
	}
	seed(evAssignedOtherAccount, acctB)

	perms := &permissionLog{}
	conn, err := grpc.NewClient(ready.Address, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(perms.interceptor))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	client := authz.New(authz.ModeOn, accountsv1.NewAccountsServiceClient(conn), zap.NewNop())
	access := service.NewOrganizerAccess(client, authz.ModeOn, owners, tokenEvents{}, nil, nil, zap.NewNop())
	scanHandler := handler.NewScanHandler(
		service.NewScanService(credRepo, scanRepo, gen, zap.NewNop()),
		service.NewAttendanceService(credRepo, policyRepo, scanRepo), zap.NewNop(),
	).WithAccess(access)

	checkIn := func(user, header, eventID string) *httptest.ResponseRecorder {
		body := `{"token":"` + tokens[eventID] + `","eventId":"` + eventID + `","deviceId":"gate-1"}`
		req := httptest.NewRequest(http.MethodPost, "/api/attendance/scan/check-in", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Organizer-Account", header)
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(req, rec)
		c.Set(middleware.ContextKeyUserID, user)
		_ = scanHandler.CheckIn(c)
		return rec
	}
	count := func(q string, args ...any) int {
		var n int
		require.NoError(t, pool.QueryRow(ctx, q, args...).Scan(&n))
		return n
	}
	status := func(eventID string) string {
		var s string
		require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM admission_credentials WHERE id = $1`, credIDs[eventID]).Scan(&s))
		return s
	}
	admitted := func(eventID string) int {
		return count(`SELECT COUNT(*) FROM scan_events WHERE event_id = $1 AND result = 'ADMITTED'`, eventID)
	}
	totalScans := func() int { return count(`SELECT COUNT(*) FROM scan_events`) }
	usedCreds := func() int { return count(`SELECT COUNT(*) FROM admission_credentials WHERE status = 'USED'`) }

	require.Zero(t, totalScans(), "fresh database")
	require.Zero(t, usedCreds(), "fresh database")

	denied := func(t *testing.T, user, header, eventID string) []permissionCall {
		t.Helper()
		scansBefore, usedBefore, asked := totalScans(), usedCreds(), perms.count()
		rec := checkIn(user, header, eventID)
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Equal(t, scansBefore, totalScans(), "a refused check-in persists no scan record of any kind")
		assert.Zero(t, admitted(eventID), "no admission for the refused ticket")
		assert.Equal(t, usedBefore, usedCreds(), "no credential consumed")
		assert.Equal(t, "ISSUED", status(eventID), "the ticket stays issued")
		return perms.since(asked)
	}

	t.Run("assigned door staff is admitted once", func(t *testing.T) {
		asked := perms.count()
		rec := checkIn(doorA, acctA, evAllowed)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"result":"valid"`)
		assert.Equal(t, 1, admitted(evAllowed), "exactly one persisted ADMITTED record")
		assert.Equal(t, 1, totalScans())
		assert.Equal(t, 1, usedCreds(), "exactly one consumption")
		assert.Equal(t, "USED", status(evAllowed))
		var scanner, device string
		require.NoError(t, pool.QueryRow(ctx, `SELECT scanner_user_id::text, device_id FROM scan_events WHERE event_id = $1`, evAllowed).Scan(&scanner, &device))
		assert.Equal(t, doorA, scanner)
		assert.Equal(t, "gate-1", device)

		calls := perms.since(asked)
		require.Len(t, calls, 1)
		assert.Equal(t, doorA, calls[0].Request.GetUserId())
		assert.Equal(t, "attendance.scan", calls[0].Request.GetPermission())
		assert.Equal(t, acctA, calls[0].Request.GetAccountId())
		assert.Equal(t, evAllowed, calls[0].Request.GetEventId())
		assert.True(t, calls[0].Response.GetAllowed())
	})

	t.Run("same staff, other event of the same account, is refused as out of scope", func(t *testing.T) {
		calls := denied(t, doorA, acctA, evWrongEvent)
		require.Len(t, calls, 1)
		assert.Equal(t, acctA, calls[0].Request.GetAccountId())
		assert.Equal(t, evWrongEvent, calls[0].Request.GetEventId())
		assert.Equal(t, accountsv1.ReasonCode_REASON_CODE_OUT_OF_SCOPE, calls[0].Response.GetReasonCode())
	})

	t.Run("a non-member is refused as not a member", func(t *testing.T) {
		calls := denied(t, stranger, acctA, evNonMember)
		require.Len(t, calls, 1)
		assert.Equal(t, stranger, calls[0].Request.GetUserId())
		assert.Equal(t, acctA, calls[0].Request.GetAccountId())
		assert.Equal(t, accountsv1.ReasonCode_REASON_CODE_NOT_MEMBER, calls[0].Response.GetReasonCode())
	})

	t.Run("another account's staff naming the event's account is not a member of it", func(t *testing.T) {
		calls := denied(t, doorB, acctA, evCrossHeaderA)
		require.Len(t, calls, 1)
		assert.Equal(t, acctA, calls[0].Request.GetAccountId(), "the event's own account is asked about")
		assert.Equal(t, accountsv1.ReasonCode_REASON_CODE_NOT_MEMBER, calls[0].Response.GetReasonCode())
	})

	t.Run("another account's staff naming their own account is stopped before any permission call", func(t *testing.T) {
		calls := denied(t, doorB, acctB, evCrossHeaderB)
		assert.Empty(t, calls, "the selector does not match the event's account, so authorization is never asked")
	})

	t.Run("the other account's own staff is admitted on their own event", func(t *testing.T) {
		rec := checkIn(doorB, acctB, evAssignedOtherAccount)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, 1, admitted(evAssignedOtherAccount))
		assert.Equal(t, "USED", status(evAssignedOtherAccount))
	})

	assert.Equal(t, 2, totalScans(), "only the two allowed check-ins persisted anything")
	assert.Equal(t, 2, usedCreds())
}
