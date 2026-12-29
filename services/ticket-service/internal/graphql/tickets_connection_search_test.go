package graph_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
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

type pagingRepo struct {
	hydrationRepo
	after []string
}

func (r *pagingRepo) FindAll(_ context.Context, p repository.PaginationParams) ([]*repository.Ticket, error) {
	r.after = append(r.after, p.After)
	return []*repository.Ticket{{ID: "mongo"}}, nil
}

func TestTicketsConnection_KeepCursorOrdering(t *testing.T) {
	for _, online := range []bool{false, true} {
		repo := &pagingRepo{hydrationRepo: hydrationRepo{tickets: map[string]*repository.Ticket{"a": {ID: "a"}, "b": {ID: "b"}}}}
		svc := service.NewTicketService(repo, nil, zap.NewNop(), nil, nil)
		if online {
			client, err := search.NewClient(rankedIndex(t, []string{"a", "b"}).URL, "tickets", zap.NewNop())
			require.NoError(t, err)
			svc.WithSearchClient(client)
		}
		query := (&graph.Resolver{TicketService: svc, Config: &config.Config{SearchBackend: "opensearch"}}).Query()
		term, mongo, ranked := "show", "123:prev", "os:2:a"
		filter := &graph.TicketFilter{Search: &term}
		page, err := query.TicketsConnection(t.Context(), filter, nil, &mongo)
		require.NoError(t, err)
		require.Equal(t, "mongo", page.Edges[0].Node.ID)
		require.Equal(t, []string{mongo}, repo.after)
		page, err = query.TicketsConnection(t.Context(), filter, nil, &ranked)
		if online {
			require.NoError(t, err)
			require.Equal(t, "b", page.Edges[0].Node.ID)
		} else {
			require.Error(t, err)
			require.Nil(t, page)
			first, err := query.TicketsConnection(t.Context(), filter, nil, nil)
			require.NoError(t, err)
			require.Equal(t, "mongo", first.Edges[0].Node.ID)
			require.Equal(t, []string{mongo, ""}, repo.after)
		}
		for _, bad := range []string{"os:NaN:a", "os:2:", "junk", "123:"} {
			_, err := query.TicketsConnection(t.Context(), filter, nil, &bad)
			require.Error(t, err)
		}
		_, err = query.TicketsConnection(t.Context(), nil, nil, &ranked)
		require.Error(t, err)
	}
}

func TestOrderedSearchPinsMembershipAndFailsAboveLimit(t *testing.T) {
	term := "show"
	order := graph.TicketSortDate
	filter := &graph.TicketFilter{Sort: &order, Search: &term}
	repo := &pagingRepo{}
	svc := service.NewTicketService(repo, nil, zap.NewNop(), nil, nil)
	query := (&graph.Resolver{TicketService: svc}).Query()
	client, err := search.NewClient(rankedIndex(t, []string{"mongo"}).URL, "tickets", zap.NewNop())
	require.NoError(t, err)
	svc.WithSearchClient(client)
	page, err := query.TicketsConnection(t.Context(), filter, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "d1:o:-:mongo", *page.PageInfo.EndCursor)
	svc.WithSearchClient(nil)
	_, err = query.TicketsConnection(t.Context(), filter, nil, page.PageInfo.EndCursor)
	require.Error(t, err)
	wrong := "p1:m:10:other"
	_, err = query.TicketsConnection(t.Context(), filter, nil, &wrong)
	require.ErrorIs(t, err, service.ErrCatalogCursor)
	ids := make([]string, 1001)
	for i := range ids {
		ids[i] = strconv.Itoa(i)
	}
	client, err = search.NewClient(rankedIndex(t, ids).URL, "tickets", zap.NewNop())
	require.NoError(t, err)
	svc.WithSearchClient(client)
	_, err = query.TicketsConnection(t.Context(), filter, nil, nil)
	require.ErrorIs(t, err, service.ErrCatalogLimit)
	mongo := "d1:m:-:first"
	page, err = query.TicketsConnection(t.Context(), filter, nil, &mongo)
	require.NoError(t, err)
	require.Equal(t, "d1:m:-:mongo", *page.PageInfo.EndCursor)
}
