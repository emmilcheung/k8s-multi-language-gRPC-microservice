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
	pgrepo "github.com/acme/attendance-service/internal/repository/postgres"
	"github.com/acme/attendance-service/internal/service"
)

// A customer must be told why a pass was not sent, through the router
// configuration that hides subgraph error messages.
func TestSendAdmissionPass_HelmRouter(t *testing.T) {
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("attendance_send_pass"), tcpostgres.WithUsername("attendance_user"),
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
	issuer := service.NewIssuanceService(credRepo, qr.NewGenerator(checkInSigningKey), 0, zap.NewNop())
	buyer, friend := uuid.NewString(), uuid.NewString()
	svc := service.NewAttendanceServiceWithLookups(credRepo, pgrepo.NewPolicyRepo(pool), pgrepo.NewScanRepo(pool),
		nil, emailDirectory{"friend@example.com": friend, "me@example.com": buyer})
	router := startHelmRouter(ctx, t, &gqlgraph.Resolver{Svc: svc})

	pass := func(status string) (credentialID string) {
		orderID := uuid.NewString()
		require.NoError(t, issuer.OnOrderCompleted(ctx, kafka.OrderCompletedData{
			OrderID: orderID, UserID: buyer, TicketID: uuid.NewString(), Quantity: 1,
		}))
		require.NoError(t, pool.QueryRow(ctx,
			`UPDATE admission_credentials SET status = $2 WHERE order_id = $1 RETURNING id`,
			orderID, status).Scan(&credentialID))
		return credentialID
	}
	send := func(sender, credentialID, email string) string {
		return askRouter(ctx, t, router, sender, "",
			`mutation($input: TransferAdmissionCredentialInput!) { sendAdmissionPass(input: $input) { outcome } }`,
			map[string]string{"credentialId": credentialID, "recipientEmail": email}).outcome(t, "sendAdmissionPass")
	}

	open := pass("ISSUED")
	assert.Equal(t, "NOT_HELD", send(uuid.NewString(), open, "friend@example.com"))
	assert.Equal(t, "NOT_HELD", send(buyer, uuid.NewString(), "friend@example.com"))
	assert.Equal(t, "NOT_HELD", send(buyer, "nope", "friend@example.com"))
	assert.Equal(t, "RECIPIENT_NOT_FOUND", send(buyer, open, "nobody@example.com"))
	assert.Equal(t, "RECIPIENT_IS_SELF", send(buyer, open, "me@example.com"))
	assert.Equal(t, "SENT", send(buyer, open, "friend@example.com"))
	assert.Equal(t, "ALREADY_PENDING", send(buyer, open, "friend@example.com"))
	assert.Equal(t, "ALREADY_USED", send(buyer, pass("USED"), "friend@example.com"))
	assert.Equal(t, "NO_LONGER_VALID", send(buyer, pass("REVOKED"), "friend@example.com"))
}
