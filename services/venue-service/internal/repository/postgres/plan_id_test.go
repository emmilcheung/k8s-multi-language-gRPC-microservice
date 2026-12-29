package postgres

import (
	"testing"

	"github.com/acme/venue-service/internal/repository"
	"github.com/stretchr/testify/require"
)

// PostgreSQL refuses to compare a UUID column with such an id. That is a plan
// that does not exist, not a failure, and callers must be able to tell them apart.
func TestFindByID_ShouldNotFindAPlanUnderAnUnreadableID(t *testing.T) {
	repo := &PlanRepo{}
	for _, id := range []string{"not-a-plan", "", "0a1b2c3d-1111-4111-8111-abcdefabcde"} {
		_, err := repo.FindByID(t.Context(), id)
		require.ErrorIs(t, err, repository.ErrPlanNotFound, id)
	}
}
