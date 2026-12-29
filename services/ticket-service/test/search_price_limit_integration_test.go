//go:build integration

package integration_test

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/acme/ticket-service/internal/config"
	graph "github.com/acme/ticket-service/internal/graphql"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/acme/ticket-service/internal/search"
	"github.com/acme/ticket-service/internal/service"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// The index holds the price as a float in whole cents, rounded its own way. The limits
// must follow the amount a buyer sees, on documents that are already indexed.
func TestSearch_ShouldApplyPriceLimitsToTheAmountShown_WhenPricesHaveFourDecimals(t *testing.T) {
	url := requireSearchTestURL(t)
	const idx = "tickets_price_limit_test"
	deleteTestIndex(t, url, idx)
	t.Cleanup(func() { deleteTestIndex(t, url, idx) })
	c, err := search.NewClient(url, idx, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, c.EnsureIndex(t.Context()))

	var stored []*repository.Ticket
	for i, price := range []string{
		"50.004", "50.005", "24.995", "24.994", "1.005", "1.0049", "10.075", "19.99", "24.755", "-5.00", "abc",
	} {
		plain := &repository.Ticket{ID: price, Title: "Festival", Price: price, Quota: 5}
		linked := &repository.Ticket{ID: "plan " + price, Title: "Festival", Price: price, SeatingPlanID: "plan"}
		stored = append(stored, plain, linked)
		for n, ticket := range []*repository.Ticket{plain, linked} {
			indexed, _ := strconv.ParseFloat(price, 64) // as the indexer does, zero when unreadable
			seedDoc(t, c, search.Doc{ID: ticket.ID, Version: 2*i + n + 1, Title: "Festival", Price: indexed, SeatingPlanID: ticket.SeatingPlanID})
		}
	}
	refreshIndex(t, url, idx)
	svc := service.NewTicketService(newFakeTicketRepo(stored...), &noopPublisher{}, zap.NewNop(), &stubVenueClient{}, &stubSavedEventRepo{})
	svc.WithSearchClient(c)

	for _, tc := range []struct {
		low, high float64
		want      []string
	}{
		{26, 50, []string{"50.004"}},
		{25, 40, []string{"24.995"}},
		{0, 1, []string{"1.0049"}},
		{1.01, 1.01, []string{"1.005"}},
		{10.08, 10.08, []string{"10.075"}},
		{19.99, 19.99, []string{"19.99"}},
		{24.76, 24.76, []string{"24.755"}},
		{0, 100, []string{"50.004", "50.005", "24.995", "24.994", "1.005", "1.0049", "10.075", "19.99", "24.755"}},
	} {
		for _, size := range []int{1, 3, 50} {
			t.Run(fmt.Sprintf("%v to %v by %d", tc.low, tc.high, size), func(t *testing.T) {
				var plain []string
				linked, after := 0, ""
				for range 50 {
					rows, next, exhausted, err := svc.SearchTickets(t.Context(), repository.PaginationParams{
						Search: "Festival", MinPrice: &tc.low, MaxPrice: &tc.high, Limit: size,
					}, after)
					require.NoError(t, err)
					for _, row := range rows {
						if row.Ticket.SeatingPlanID == "" {
							plain = append(plain, row.Ticket.ID)
						} else {
							linked++
						}
					}
					if exhausted {
						break
					}
					after = next
				}
				require.ElementsMatch(t, tc.want, plain)
				require.Equal(t, 11, linked, "the price of a plan is checked by the catalog")
			})
		}
	}

	t.Run("price that no order can hold", func(t *testing.T) {
		prices := []string{"9999999999.98", "9999999999.99", "9999999999.994", "9999999999.995", "10000000000.00", "999999999999999.9999"}
		var limits []*repository.Ticket
		for i, price := range prices {
			limits = append(limits, &repository.Ticket{ID: price, Title: "Gala", Price: price, Quota: 5})
			indexed, _ := strconv.ParseFloat(price, 64)
			seedDoc(t, c, search.Doc{ID: price, Version: 100 + i, Title: "Gala", Price: indexed})
		}
		refreshIndex(t, url, idx)
		svc := service.NewTicketService(newFakeTicketRepo(limits...), &noopPublisher{}, zap.NewNop(), &stubVenueClient{}, &stubSavedEventRepo{})
		svc.WithSearchClient(c)
		low := 1.0
		for _, tc := range []struct {
			low  *float64
			want []string
		}{{&low, prices[:3]}, {nil, prices}} {
			rows, _, _, err := svc.SearchTickets(t.Context(), repository.PaginationParams{Search: "Gala", MinPrice: tc.low, Limit: 50}, "")
			require.NoError(t, err)
			var got []string
			for _, row := range rows {
				got = append(got, row.Ticket.ID)
			}
			require.ElementsMatch(t, tc.want, got)
		}
	})

	t.Run("pages of the public query", func(t *testing.T) {
		query := (&graph.Resolver{TicketService: svc, Config: &config.Config{SearchBackend: "opensearch"}}).Query()
		term, low, high, first := "Festival", 25, 50, 1
		plain := graph.TicketTypeGeneralAdmission
		var after *string
		var got []string
		for range 50 {
			page, err := query.TicketsConnection(t.Context(), &graph.TicketFilter{Search: &term, MinPrice: &low, MaxPrice: &high, TicketType: &plain}, &first, after)
			require.NoError(t, err)
			for _, edge := range page.Edges {
				got = append(got, edge.Node.ID)
			}
			if !page.PageInfo.HasNextPage {
				break
			}
			require.NotNil(t, page.PageInfo.EndCursor)
			after = page.PageInfo.EndCursor
		}
		want := []string{"24.995", "50.004"}
		for _, ticket := range stored {
			if ticket.SeatingPlanID != "" {
				want = append(want, ticket.ID)
			}
		}
		require.ElementsMatch(t, want, got, "each match exactly once")
	})
}
