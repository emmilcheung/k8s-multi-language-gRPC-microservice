package hold

import (
	"context"
	"errors"
	"fmt"
	"io"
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

// pipelineHook lets a test decide what a pipeline round trip does.
type pipelineHook struct {
	redis.Hook
	onPipeline func(ctx context.Context, cmds []redis.Cmder, next redis.ProcessPipelineHook) error
}

func (h pipelineHook) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (h pipelineHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (h pipelineHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if len(cmds) == 0 || cmds[0].Name() != "exists" { // leave connection setup alone
			return next(ctx, cmds)
		}
		return h.onPipeline(ctx, cmds, next)
	}
}

func availabilityWithHook(t *testing.T, seats []*repository.Seat, hook redis.Hook) *Manager {
	t.Helper()
	mr := miniredis.RunT(t) // holds no hold keys: every EXISTS would answer 0
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DisableIdentity: true})
	t.Cleanup(func() { _ = rdb.Close() })
	rdb.AddHook(hook)
	return NewManager(rdb, seatsOnlyRepo{seats: seats}, planOnlyRepo{}, time.Minute, zap.NewNop())
}

// A pipeline that dies after Redis answered leaves its commands looking
// successful with zero results. Those zeros are not "key gone": the seats stay
// held, because freeing a seat someone still holds is the unsafe direction.
func TestGetAvailability_TransportFailureKeepsSeatsHeldEvenIfCommandsLookOK(t *testing.T) {
	m := availabilityWithHook(t, heldSeats(3), pipelineHook{onPipeline: func(ctx context.Context, cmds []redis.Cmder, next redis.ProcessPipelineHook) error {
		require.NoError(t, next(ctx, cmds)) // commands now carry err == nil, value 0
		return io.ErrUnexpectedEOF
	}})

	snap, err := m.GetAvailability(context.Background(), "p")
	require.NoError(t, err, "a Redis failure with a live caller falls back to PostgreSQL")
	assert.Equal(t, map[string]int{"held": 3}, snap.Counts)
}

// Only a live caller gets the conservative fallback. When the caller's own
// context ended, the request fails instead of returning a partial answer.
func TestGetAvailability_CallerCancellationAndDeadlinePropagate(t *testing.T) {
	t.Run("cancelled during the pipeline", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		m := availabilityWithHook(t, heldSeats(3), pipelineHook{onPipeline: func(ctx2 context.Context, cmds []redis.Cmder, next redis.ProcessPipelineHook) error {
			cancel()
			return io.ErrUnexpectedEOF // what a cancelled round trip looks like
		}})
		_, err := m.GetAvailability(ctx, "p")
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("deadline passed during the pipeline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		m := availabilityWithHook(t, heldSeats(3), pipelineHook{onPipeline: func(ctx2 context.Context, cmds []redis.Cmder, next redis.ProcessPipelineHook) error {
			<-ctx2.Done()
			require.NoError(t, next(context.Background(), cmds)) // looks successful, zero results
			return nil
		}})
		_, err := m.GetAvailability(ctx, "p")
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("already cancelled before any pipeline", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		m := availabilityWithHook(t, heldSeats(3), pipelineHook{onPipeline: func(context.Context, []redis.Cmder, redis.ProcessPipelineHook) error {
			t.Fatal("no pipeline should be sent for a cancelled caller")
			return nil
		}})
		_, err := m.GetAvailability(ctx, "p")
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("live caller with a Redis error does not fail", func(t *testing.T) {
		m := availabilityWithHook(t, heldSeats(3), pipelineHook{onPipeline: func(context.Context, []redis.Cmder, redis.ProcessPipelineHook) error {
			return errors.New("redis exploded")
		}})
		snap, err := m.GetAvailability(context.Background(), "p")
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"held": 3}, snap.Counts)
	})
}

// A failure in one batch must not free its seats, nor stop later batches from
// being checked once Redis answers again, and batches stay bounded (no serial fallback).
func TestGetAvailability_FailedBatchStaysHeldOthersStillChecked(t *testing.T) {
	var pipelines int
	seats := heldSeats(2 * holdCheckBatch)
	m := availabilityWithHook(t, seats, pipelineHook{onPipeline: func(ctx context.Context, cmds []redis.Cmder, next redis.ProcessPipelineHook) error {
		pipelines++
		assert.LessOrEqual(t, len(cmds), holdCheckBatch)
		if pipelines == 1 {
			return io.ErrUnexpectedEOF
		}
		return next(ctx, cmds)
	}})

	snap, err := m.GetAvailability(context.Background(), "p")
	require.NoError(t, err)
	assert.Equal(t, 2, pipelines, "one pipeline per batch, no per-seat retry")
	assert.Equal(t, map[string]int{"held": holdCheckBatch, "available": holdCheckBatch}, snap.Counts)
	assert.Equal(t, "held", snap.SeatMap[seats[0].ID].Status)
	assert.Equal(t, "available", snap.SeatMap[seats[len(seats)-1].ID].Status)
}
