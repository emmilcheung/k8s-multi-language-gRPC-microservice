package grpcserver_test

import (
	"context"
	"encoding/hex"
	"net"
	"testing"

	grpcserver "github.com/acme/venue-service/internal/grpc"
	"github.com/acme/venue-service/internal/repository"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

// seatingPlanWire is GetSeatingPlanResponse{plan-1, ticket-1, active, auto,
// section} as bytes. order-service decodes the same literal in
// SeatingModeMismatchTest, so a changed field number or type fails on one side.
const seatingPlanWire = "0a06706c616e2d3112087469636b65742d311a06616374697665" +
	"22046175746f2a0773656374696f6e"

type onePlanRepo struct{ nopPlanRepo }

func (*onePlanRepo) FindByID(context.Context, string) (*repository.SeatingPlan, error) {
	return &repository.SeatingPlan{
		ID: "plan-1", TicketID: "ticket-1", Status: repository.PlanStatusActive,
		AssignmentMode: "auto", PricingMode: "section",
	}, nil
}

func TestGetSeatingPlan_SendsAssignmentAndPricingModeOverTheWire(t *testing.T) {
	lis := bufconn.Listen(1 << 16)
	srv := grpc.NewServer()
	venuev1.RegisterVenueServiceServer(srv, grpcserver.NewVenueGrpcServer(
		&stubReservationRepo{}, &nopSectionRepo{}, &onePlanRepo{}, &nopTicketClient{}, zap.NewNop()))
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	got, err := venuev1.NewVenueServiceClient(conn).GetSeatingPlan(context.Background(),
		&venuev1.GetSeatingPlanRequest{PlanId: "plan-1"})
	require.NoError(t, err)

	assert.Equal(t, "auto", got.GetAssignmentMode())
	assert.Equal(t, "section", got.GetPricingMode())
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(got)
	require.NoError(t, err)
	assert.Equal(t, seatingPlanWire, hex.EncodeToString(raw))
}
