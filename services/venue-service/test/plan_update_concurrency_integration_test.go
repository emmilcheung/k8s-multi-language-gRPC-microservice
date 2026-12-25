package test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/acme/venue-service/internal/authz"
	"github.com/acme/venue-service/internal/handler"
	"github.com/acme/venue-service/internal/repository"
	pgrepo "github.com/acme/venue-service/internal/repository/postgres"
	"github.com/acme/venue-service/internal/security"
	"github.com/acme/venue-service/internal/service"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func ptr[T any](v T) *T { return &v }

// newAutoPlan stores an auto-assigned, section-priced plan limited to 4 seats.
func newAutoPlan(t *testing.T, pool *pgxpool.Pool) *repository.SeatingPlan {
	t.Helper()
	ctx := context.Background()
	venue := &repository.Venue{OrganizerID: user1, Name: "Hall", Capacity: 10, Timezone: "UTC"}
	require.NoError(t, pgrepo.NewVenueRepo(pool).Create(ctx, venue))
	plan := &repository.SeatingPlan{
		VenueID: venue.ID, TicketID: uuid.NewString(), OrganizerID: user1, Name: "Old",
		MaxSeatsPerOrder: 4, AssignmentMode: "auto", PricingMode: "section",
	}
	require.NoError(t, pgrepo.NewPlanRepo(pool).Create(ctx, plan))
	return plan
}

// interleavedPlanRepo runs another writer right after the first read, the point
// at which an update that writes back what it read would undo that writer.
type interleavedPlanRepo struct {
	*pgrepo.PlanRepo
	afterRead func()
}

func (r *interleavedPlanRepo) FindByID(ctx context.Context, id string) (*repository.SeatingPlan, error) {
	plan, err := r.PlanRepo.FindByID(ctx, id)
	if run := r.afterRead; run != nil {
		r.afterRead = nil
		run()
	}
	return plan, err
}

func TestPlanUpdate_KeepsAChangeCommittedAfterTheRequestReadThePlan(t *testing.T) {
	pool := startBackfillPool(t)
	ctx := context.Background()
	plan := newAutoPlan(t, pool)
	repo := &interleavedPlanRepo{PlanRepo: pgrepo.NewPlanRepo(pool)}
	repo.afterRead = func() {
		_, _, err := repo.Update(ctx, plan.ID, user1, repository.PlanChanges{
			AssignmentMode: ptr("manual"), MaxSeatsPerOrder: ptr(6),
		})
		require.NoError(t, err)
	}

	org := service.NewOrganizerAccess(allowEverything{}, authz.ModeLog, nil, pgrepo.NewTxRunner(pool), zap.NewNop())
	e := echo.New()
	handler.NewPlanHandler(repo, pgrepo.NewSectionRepo(pool), security.NewUserIDSignatureValidator(""), zap.NewNop()).
		WithAccess(handler.NewAccess(security.NewCallerVerifier(""), org), pgrepo.NewVenueRepo(pool)).
		RegisterRoutes(e.Group("/api/seating-plans"))
	req := httptest.NewRequest(http.MethodPut, "/api/seating-plans/"+plan.ID, strings.NewReader(`{"name":"New"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set("X-User-Id", user1)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	stored, err := repo.PlanRepo.FindByID(ctx, plan.ID)
	require.NoError(t, err)
	var response repository.SeatingPlan
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	for _, got := range []*repository.SeatingPlan{stored, &response} {
		assert.Equal(t, "New", got.Name)
		assert.Equal(t, "manual", got.AssignmentMode)
		assert.Equal(t, 6, got.MaxSeatsPerOrder)
		assert.Equal(t, "section", got.PricingMode)
	}

	var before, after string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT before::text, after::text FROM audit_log WHERE resource = $1`, "seating_plan:"+plan.ID).Scan(&before, &after))
	assert.JSONEq(t, `{"name":"Old"}`, before)
	assert.JSONEq(t, `{"name":"New"}`, after)
}

// The other writer has not committed yet when the update starts: the update
// waits for it, then keeps its values and reports them as the previous ones.
func TestPlanUpdate_WaitsForAWriterStillInProgress(t *testing.T) {
	pool := startBackfillPool(t)
	ctx := context.Background()
	plan := newAutoPlan(t, pool)
	repo := pgrepo.NewPlanRepo(pool)

	type result struct {
		before, after *repository.SeatingPlan
		err           error
	}
	done := make(chan result, 1)
	require.NoError(t, pgrepo.NewTxRunner(pool).InTx(ctx, func(txCtx context.Context, _ pgx.Tx) error {
		_, _, err := repo.Update(txCtx, plan.ID, user1, repository.PlanChanges{AssignmentMode: ptr("manual")})
		require.NoError(t, err)
		go func() {
			before, after, err := repo.Update(ctx, plan.ID, user1, repository.PlanChanges{Name: ptr("New")})
			done <- result{before, after, err}
		}()
		require.Eventually(t, func() bool {
			var waiting int
			err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock'`).Scan(&waiting)
			return err == nil && waiting == 1
		}, 10*time.Second, 20*time.Millisecond)
		return nil
	}))

	got := <-done
	require.NoError(t, got.err)
	assert.Equal(t, "Old", got.before.Name)
	assert.Equal(t, "manual", got.before.AssignmentMode)
	assert.Equal(t, "New", got.after.Name)
	assert.Equal(t, "manual", got.after.AssignmentMode)
}
