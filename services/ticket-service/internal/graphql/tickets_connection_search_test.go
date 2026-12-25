package graph_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/acme/ticket-service/internal/config"
	graph "github.com/acme/ticket-service/internal/graphql"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/acme/ticket-service/internal/search"
	"github.com/acme/ticket-service/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// hydrationRepo serves only the lookup that turns search hits into tickets.
type hydrationRepo struct {
	repository.TicketRepository
	tickets map[string]*repository.Ticket
}

func (r hydrationRepo) FindByIDs(_ context.Context, ids []string) ([]*repository.Ticket, error) {
	out := make([]*repository.Ticket, len(ids))
	for i, id := range ids {
		out[i] = r.tickets[id]
	}
	return out, nil
}

// rankedIndex answers _search with ids in the given order, honouring size and
// search_after as OpenSearch does.
func rankedIndex(t *testing.T, ids []string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Size        int   `json:"size"`
			SearchAfter []any `json:"search_after"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		start := 0
		if len(req.SearchAfter) == 2 {
			id, _ := req.SearchAfter[1].(string)
			start = slices.Index(ids, id) + 1
		}
		hits := []map[string]any{}
		for i := start; i < len(ids) && len(hits) < req.Size; i++ {
			hits = append(hits, map[string]any{"_id": ids[i], "sort": []any{float64(len(ids) - i), ids[i]}})
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"hits": map[string]any{"hits": hits}}))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A page can fill partway through a batch of search hits; the matches after it
// must still be reachable.
func TestTicketsConnection_SearchPagesReturnEveryMatchOnce(t *testing.T) {
	ga := repository.Ticket{TicketType: "GA", Quota: 5}
	seated := repository.Ticket{TicketType: repository.TicketTypeSeatedAuto, SeatingPlanID: "plan-1"}
	soldOut := repository.Ticket{TicketType: "GA", Quota: 5, Sold: 5}

	order := []string{"a", "b", "c", "d", "e", "f", "g"}
	kinds := []repository.Ticket{seated, seated, soldOut, seated, seated, ga, ga}
	tickets := map[string]*repository.Ticket{}
	for i, id := range order {
		ticket := kinds[i]
		ticket.ID = id
		tickets[id] = &ticket
	}

	term, yes := "rockfest", true
	seatedType, gaType := graph.TicketTypeSeated, graph.TicketTypeGeneralAdmission
	cases := []struct {
		name   string
		filter graph.TicketFilter
		want   []string
	}{
		{"seated", graph.TicketFilter{Search: &term, TicketType: &seatedType}, []string{"a", "b", "d", "e"}},
		{"general admission", graph.TicketFilter{Search: &term, TicketType: &gaType}, []string{"c", "f", "g"}},
		{"available only", graph.TicketFilter{Search: &term, AvailableOnly: &yes}, []string{"a", "b", "d", "e", "f", "g"}},
	}

	// Every index size, so that the batch that fills a page is sometimes also
	// the last one the index returns.
	for size := 1; size <= len(order); size++ {
		client, err := search.NewClient(rankedIndex(t, order[:size]).URL, "tickets", zap.NewNop())
		require.NoError(t, err)
		svc := service.NewTicketService(hydrationRepo{tickets: tickets}, nil, zap.NewNop(), nil, nil)
		svc.WithSearchClient(client)
		resolver := &graph.Resolver{TicketService: svc, Config: &config.Config{SearchBackend: "opensearch"}}

		for _, tc := range cases {
			var want []string
			for _, id := range tc.want {
				if slices.Index(order, id) < size {
					want = append(want, id)
				}
			}
			for first := 1; first <= len(order)+1; first++ {
				var got []string
				var after *string
				for range len(order) + 1 {
					page, err := resolver.Query().TicketsConnection(context.Background(), &tc.filter, &first, after)
					require.NoError(t, err)
					for _, edge := range page.Edges {
						got = append(got, edge.Node.ID)
					}
					if !page.PageInfo.HasNextPage {
						break
					}
					after = page.PageInfo.EndCursor
				}
				assert.Equal(t, want, got, "%s, index size=%d, first=%d", tc.name, size, first)
			}
		}
	}
}
