package test

import (
	"context"
	"testing"
	"time"

	"github.com/acme/venue-service/internal/hold"
	"github.com/acme/venue-service/internal/repository"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type aclSeatRepo struct {
	hold.ExtendedSectionRepo
	seats []*repository.Seat
}

func (r aclSeatRepo) FindSeatsByPlan(context.Context, string) ([]*repository.Seat, error) {
	return r.seats, nil
}

type aclPlanRepo struct{ repository.PlanRepository }

func (aclPlanRepo) FindByID(context.Context, string) (*repository.SeatingPlan, error) {
	return &repository.SeatingPlan{}, nil
}

// A real Redis whose ACL answers one key of a pipeline with NOPERM must not
// poison the others: the two confirmed-missing hold keys free their seats, and
// the seat whose lookup was refused stays held because nothing confirmed it.
func TestAvailability_RedisACLDeniesOneKeyOfThePipeline(t *testing.T) {
	ctx := context.Background()
	const plan = "acl-plan"
	addr := startRedisContainer(t, ctx,
		"--user", "app", "on", ">pw",
		"~venue:{"+plan+"}:version",
		"~venue:{"+plan+"}:hold:seat-1",
		"~venue:{"+plan+"}:hold:seat-3",
		"+@all",
		"--user", "default", "on", "nopass", "~*", "+@all",
	)
	rdb := redis.NewClient(&redis.Options{Addr: addr, Username: "app", Password: "pw", MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })

	// Sanity: the ACL really denies the second key and allows the others.
	require.NoError(t, rdb.Exists(ctx, "venue:{"+plan+"}:hold:seat-1").Err())
	require.ErrorContains(t, rdb.Exists(ctx, "venue:{"+plan+"}:hold:seat-2").Err(), "NOPERM")
	require.NoError(t, rdb.Exists(ctx, "venue:{"+plan+"}:hold:seat-3").Err())

	seats := make([]*repository.Seat, 3)
	for i := range seats {
		seats[i] = &repository.Seat{ID: "seat-" + itoa(i+1), SectionID: "sec", Status: repository.SeatStatusHeld}
	}
	m := hold.NewManager(rdb, aclSeatRepo{seats: seats}, aclPlanRepo{}, time.Minute, zap.NewNop())

	snap, err := m.GetAvailability(ctx, plan)
	require.NoError(t, err)
	assert.Equal(t, "available", snap.SeatMap["seat-1"].Status)
	assert.Equal(t, "held", snap.SeatMap["seat-2"].Status, "an unconfirmed seat must not be released")
	assert.Equal(t, "available", snap.SeatMap["seat-3"].Status)
}
