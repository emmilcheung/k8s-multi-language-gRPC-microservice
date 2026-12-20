package test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The seat read must be one statement however many sections the plan has, and
// held seats must be checked against Redis in a handful of pipelines, not one
// round trip each. Statuses must still be exactly what each seat's state says.
func TestAvailability_QueryCountDoesNotGrowWithSectionsOrHeldSeats(t *testing.T) {
	ctx := context.Background()
	env := newAvailabilityEnv(t, ctx)

	// Same 600 seats and 60 held seats, carved into 1, 6 and 30 sections.
	var runs []availabilityRun
	for _, sections := range []int{1, 6, 30} {
		spec := availabilitySpec{
			name: fmt.Sprintf("growth-%d", sections), sections: sections,
			rows: 600 / sections / 10, cols: 10, // always 600 seats in total
			heldLive: 30, heldExpired: 20, sold: 10,
		}
		require.Equal(t, 600, spec.totalSeats())

		planID, want := env.seed(t, ctx, spec)
		snap, err := env.mgr.GetAvailability(ctx, planID)
		require.NoError(t, err)

		require.Len(t, snap.SeatMap, len(want))
		for id, status := range want {
			assert.Equal(t, status, snap.SeatMap[id].Status, "seat %s", id)
		}
		counts := map[string]int{}
		for _, s := range want {
			counts[s]++
		}
		assert.Equal(t, counts, snap.Counts)

		runs = append(runs, env.measure(t, ctx, planID, 0, 0))
	}

	for i, r := range runs {
		assert.Equal(t, int64(1), r.seatQueries, "run %d: seat reads must not scale with sections", i)
		assert.Equal(t, runs[0].queries, r.queries, "run %d: total statements must not scale with sections", i)
		assert.LessOrEqual(t, r.redisTrips, int64(3), "run %d: 30 held seats plus the cursor read need a few trips, not one per seat", i)
	}
}
