package test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"go.uber.org/zap"

	"github.com/acme/attendance-service/internal/handler"
	"github.com/acme/attendance-service/internal/kafka"
	"github.com/acme/attendance-service/internal/migrations"
	"github.com/acme/attendance-service/internal/qr"
	pgrepo "github.com/acme/attendance-service/internal/repository/postgres"
	"github.com/acme/attendance-service/internal/security"
	"github.com/acme/attendance-service/internal/service"
)

// The answer payment-service asks for before a refund, after passes are issued,
// sent to a friend and scanned the way they are in production.
func TestPassUsage_Postgres(t *testing.T) {
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("attendance_pass_usage"), tcpostgres.WithUsername("attendance_user"),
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
	scanner := service.NewScanService(credRepo, pgrepo.NewScanRepo(pool), gen, zap.NewNop())
	friend := uuid.NewString()
	svc := service.NewAttendanceServiceWithLookups(credRepo, pgrepo.NewPolicyRepo(pool), pgrepo.NewScanRepo(pool),
		nil, emailDirectory{"friend@example.com": friend})

	e := echo.New()
	e.GET(handler.PassUsagePath,
		handler.NewPassUsageHandler(credRepo, security.NewUserIDSignatureValidator(checkInSigningKey), zap.NewNop()).Get)

	sign := func(userID string) string {
		mac := hmac.New(sha256.New, []byte(checkInSigningKey))
		_, _ = fmt.Fprintf(mac, "%s|%d", userID, time.Now().Unix()/60)
		return base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	get := func(orderID, userID, signature string) (int, map[string]interface{}) {
		req := httptest.NewRequest(http.MethodGet, "/internal/orders/"+orderID+"/pass-usage", nil)
		if userID != "" {
			req.Header.Set("X-User-Id", userID)
			req.Header.Set("X-User-Id-Sig", signature)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		var body map[string]interface{}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		return rec.Code, body
	}
	buyer := uuid.NewString()
	passUsed := func(orderID string) bool {
		status, body := get(orderID, buyer, sign(buyer))
		require.Equal(t, http.StatusOK, status)
		// Nothing about passes, holders or times: only what the refund needs.
		require.Len(t, body, 2)
		require.Equal(t, orderID, body["orderId"])
		used, ok := body["passUsed"].(bool)
		require.True(t, ok)
		return used
	}

	type pass struct{ id, eventID, token string }
	order := func(quantity int) (string, []pass) {
		orderID := uuid.NewString()
		require.NoError(t, issuer.OnOrderCompleted(ctx, kafka.OrderCompletedData{
			OrderID: orderID, UserID: buyer, TicketID: uuid.NewString(), Quantity: quantity,
		}))
		rows, err := pool.Query(ctx,
			`SELECT id::text, event_id::text, qr_token FROM admission_credentials WHERE order_id = $1`, orderID)
		require.NoError(t, err)
		defer rows.Close()
		var passes []pass
		for rows.Next() {
			var p pass
			require.NoError(t, rows.Scan(&p.id, &p.eventID, &p.token))
			passes = append(passes, p)
		}
		require.NoError(t, rows.Err())
		require.Len(t, passes, quantity)
		return orderID, passes
	}
	enter := func(p pass) {
		outcome, err := scanner.CheckIn(ctx, p.token, p.eventID, uuid.NewString(), "gate-1", nil)
		require.NoError(t, err)
		require.Equal(t, service.ScanResultValid, outcome.Result)
	}

	t.Run("an order without passes yet has none used", func(t *testing.T) {
		assert.False(t, passUsed(uuid.NewString()))
	})

	t.Run("none, some and all passes used", func(t *testing.T) {
		orderID, passes := order(3)
		other, _ := order(1)
		assert.False(t, passUsed(orderID))
		enter(passes[1])
		assert.True(t, passUsed(orderID))
		assert.False(t, passUsed(other), "another order of the same buyer")
		enter(passes[0])
		enter(passes[2])
		assert.True(t, passUsed(orderID))
	})

	t.Run("a pass sent to a friend and used counts for the order it was issued for", func(t *testing.T) {
		orderID, passes := order(2)
		_, transfer, err := svc.TransferAdmissionCredential(ctx, passes[0].id, buyer, "friend@example.com", "")
		require.NoError(t, err)
		accepted, err := svc.AcceptTransfer(ctx, transfer.ID, friend)
		require.NoError(t, err)
		require.NotNil(t, accepted.QRToken)
		assert.False(t, passUsed(orderID))

		enter(pass{id: accepted.ID, eventID: accepted.EventID, token: *accepted.QRToken})
		assert.True(t, passUsed(orderID))
	})

	t.Run("a used pass that is revoked later still counts", func(t *testing.T) {
		orderID, passes := order(1)
		enter(passes[0])
		_, err := pool.Exec(ctx, `UPDATE admission_credentials SET status = 'REVOKED' WHERE id = $1`, passes[0].id)
		require.NoError(t, err)
		assert.True(t, passUsed(orderID))
	})

	t.Run("revoking a refunded order's passes does not make them used", func(t *testing.T) {
		statuses := func(orderID string) []string {
			var out []string
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT array_agg(status::text ORDER BY status::text) FROM admission_credentials WHERE order_id = $1`,
				orderID).Scan(&out))
			return out
		}

		unused, _ := order(2)
		require.NoError(t, credRepo.RefundOrder(ctx, unused, service.PassesRevokedNotice))
		require.Equal(t, []string{"REVOKED", "REVOKED"}, statuses(unused))
		assert.False(t, passUsed(unused))

		partly, passes := order(2)
		enter(passes[0])
		require.NoError(t, credRepo.RefundOrder(ctx, partly, service.PassesRevokedNotice))
		require.Equal(t, []string{"REVOKED", "USED"}, statuses(partly))
		assert.True(t, passUsed(partly))
	})

	// The limit of this check: it sees entries that have happened, not one in progress.
	t.Run("a scan still being written is not waited for and counts once written", func(t *testing.T) {
		orderID, passes := order(1)
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx,
			`UPDATE admission_credentials SET status = 'USED', used_at = now() WHERE id = $1`, passes[0].id)
		require.NoError(t, err)

		assert.False(t, passUsed(orderID))
		require.NoError(t, tx.Commit(ctx))
		assert.True(t, passUsed(orderID))
	})

	t.Run("only a caller holding a signed identity is answered", func(t *testing.T) {
		orderID, _ := order(1)
		for name, identity := range map[string][2]string{
			"no identity":              {"", ""},
			"no signature":             {buyer, ""},
			"another user's signature": {buyer, sign(uuid.NewString())},
		} {
			status, body := get(orderID, identity[0], identity[1])
			assert.Equal(t, http.StatusUnauthorized, status, name)
			assert.NotContains(t, body, "passUsed", name)
		}
		status, body := get("not-a-uuid", buyer, sign(buyer))
		assert.Equal(t, http.StatusBadRequest, status)
		assert.NotContains(t, body, "passUsed")
	})

	// Last: it closes the pool.
	t.Run("a database failure is an error, never an unused order", func(t *testing.T) {
		pool.Close()
		status, body := get(uuid.NewString(), buyer, sign(buyer))
		assert.Equal(t, http.StatusInternalServerError, status)
		assert.NotContains(t, body, "passUsed")
	})
}
