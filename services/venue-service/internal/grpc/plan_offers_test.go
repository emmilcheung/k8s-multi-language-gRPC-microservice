package grpcserver_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/acme/venue-service/internal/repository"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/stretchr/testify/require"
)

// offerRepo answers like PostgreSQL: one id that is not a UUID fails the whole
// query, and ids come back in lower case.
type offerRepo struct {
	nopSectionRepo
	known map[string]string
}

func (r *offerRepo) ListPlanOffers(_ context.Context, ids []string) ([]repository.PlanOffer, error) {
	var out []repository.PlanOffer
	seen := map[string]bool{}
	for _, id := range ids {
		if len(id) != 36 {
			return nil, errors.New("invalid input syntax for type uuid")
		}
		id = strings.ToLower(id)
		if price, ok := r.known[id]; ok && !seen[id] {
			seen[id] = true
			out = append(out, repository.PlanOffer{PlanID: id, LowestZonePrice: price})
		}
	}
	return out, nil
}

func TestListPlanOffers_ShouldAnswerEveryReadableID(t *testing.T) {
	const floor, club = "0a1b2c3d-1111-4111-8111-abcdefabcdef", "0a1b2c3d-2222-4222-8222-abcdefabcdef"
	srv := newTestServerWithSection(nil, &offerRepo{known: map[string]string{floor: "9.00", club: "65.00"}})
	upper := strings.ToUpper(floor)

	for name, tc := range map[string]struct {
		ids  []string
		want map[string]string
	}{
		"one unreadable id":      {[]string{floor, "not-a-plan", "", club}, map[string]string{floor: "9.00", club: "65.00"}},
		"other spellings":        {[]string{upper, club}, map[string]string{upper: "9.00", club: "65.00"}},
		"two spellings together": {[]string{floor, upper}, map[string]string{floor: "9.00", upper: "9.00"}},
		"nothing readable":       {[]string{"not-a-plan"}, map[string]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := srv.ListPlanOffers(t.Context(), &venuev1.ListPlanOffersRequest{PlanIds: tc.ids})
			require.NoError(t, err)
			prices := map[string]string{}
			for _, o := range got.Offers {
				prices[o.PlanId] = o.LowestZonePrice
			}
			require.Equal(t, tc.want, prices)
		})
	}
}
