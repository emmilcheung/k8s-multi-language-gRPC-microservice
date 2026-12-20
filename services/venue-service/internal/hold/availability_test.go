package hold

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acme/venue-service/internal/repository"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type seatsOnlyRepo struct {
	ExtendedSectionRepo
	seats []*repository.Seat
}

func (r seatsOnlyRepo) FindSeatsByPlan(context.Context, string) ([]*repository.Seat, error) {
	return r.seats, nil
}

type planOnlyRepo struct{ repository.PlanRepository }

func (planOnlyRepo) FindByID(context.Context, string) (*repository.SeatingPlan, error) {
	return &repository.SeatingPlan{}, nil
}

type tripCounter struct{ n atomic.Int64 }

func (c *tripCounter) DialHook(next redis.DialHook) redis.DialHook { return next }
func (c *tripCounter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error { c.n.Add(1); return next(ctx, cmd) }
}
func (c *tripCounter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error { c.n.Add(1); return next(ctx, cmds) }
}

func heldSeats(n int) []*repository.Seat {
	seats := make([]*repository.Seat, n)
	for i := range seats {
		seats[i] = &repository.Seat{ID: fmt.Sprintf("seat-%d", i), SectionID: "sec", Status: repository.SeatStatusHeld}
	}
	return seats
}

// Held seats are checked in pipelines of at most holdCheckBatch, so a big plan
// costs a few round trips and a request is never unbounded.
func TestGetAvailability_PipelinesHeldSeatChecksInBoundedBatches(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	trips := &tripCounter{}
	rdb.AddHook(trips)

	seats := heldSeats(2*holdCheckBatch + 1)
	for _, s := range seats[:len(seats)-1] { // the last seat's hold key has expired
		require.NoError(t, rdb.Set(context.Background(), holdMetaKey("p", s.ID), "{}", time.Hour).Err())
	}
	m := NewManager(rdb, seatsOnlyRepo{seats: seats}, planOnlyRepo{}, time.Minute, zap.NewNop())

	before := trips.n.Load()
	snap, err := m.GetAvailability(context.Background(), "p")
	require.NoError(t, err)

	assert.Equal(t, int64(1+3), trips.n.Load()-before, "one cursor read plus ceil(held/batch) pipelines")
	assert.Equal(t, "available", snap.SeatMap[seats[len(seats)-1].ID].Status)
	assert.Equal(t, "held", snap.SeatMap[seats[0].ID].Status)
	assert.Equal(t, map[string]int{"held": 2 * holdCheckBatch, "available": 1}, snap.Counts)
}

// When Redis cannot answer, PostgreSQL's HELD stands: a lookup failure must not
// free a seat someone may still hold.
func TestGetAvailability_RedisFailureKeepsHeldStatus(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	mr.Close()
	t.Cleanup(func() { _ = rdb.Close() })

	m := NewManager(rdb, seatsOnlyRepo{seats: heldSeats(3)}, planOnlyRepo{}, time.Minute, zap.NewNop())
	snap, err := m.GetAvailability(context.Background(), "p")
	require.NoError(t, err)
	assert.Equal(t, map[string]int{"held": 3}, snap.Counts)
}
