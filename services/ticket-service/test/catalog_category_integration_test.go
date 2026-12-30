//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/acme/ticket-service/internal/config"
	graph "github.com/acme/ticket-service/internal/graphql"
	"github.com/acme/ticket-service/internal/handler"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/acme/ticket-service/internal/search"
	"github.com/acme/ticket-service/internal/service"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
	tcmongo "github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.uber.org/zap"
)

// One category, several, or none gives the same events through GraphQL and the
// REST list, whether MongoDB or OpenSearch matched the search words, with sold-out
// events listed only when the availability filter is off.
func TestCatalogCategories(t *testing.T) {
	ctx := context.Background()
	searchURL := requireSearchTestURL(t)
	container, err := tcmongo.Run(ctx, "mongo:7")
	require.NoError(t, err)
	defer func() { _ = container.Terminate(ctx) }()
	uri, err := container.ConnectionString(ctx)
	require.NoError(t, err)
	repo, err := repository.NewMongoTicketRepository(ctx, uri, dbName(t.Name()))
	require.NoError(t, err)
	defer func() { _ = repo.Close(ctx) }()

	const index = "tickets_category_test"
	deleteTestIndex(t, searchURL, index)
	defer deleteTestIndex(t, searchURL, index)
	client, err := search.NewClient(searchURL, index, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, client.EnsureIndex(ctx))

	all := []graph.TicketCategory{
		graph.TicketCategoryConcert, graph.TicketCategorySports, graph.TicketCategoryComedy,
		graph.TicketCategoryTheatre, graph.TicketCategoryFestival, graph.TicketCategoryOther,
	}
	add := func(id string, category graph.TicketCategory) {
		t.Helper()
		require.NoError(t, repo.Create(ctx, &repository.Ticket{
			ID: id, Title: "gala", Price: "10", UserID: "seller", Category: string(category), Quota: 1,
		}))
		seedDoc(t, client, search.Doc{ID: id, Version: 1, Title: "gala", Price: 10, Category: string(category)})
	}
	for _, category := range all {
		add(string(category), category)
	}
	// A sold-out general-admission event can be stored with an empty plan id.
	// Create leaves an empty one out, so it is written directly.
	const soldOut = "COMEDY-SOLD-OUT"
	require.NoError(t, repo.Create(ctx, &repository.Ticket{
		ID: soldOut, Title: "gala", Price: "10", UserID: "seller", Category: "COMEDY", Quota: 1, Sold: 1,
	}))
	db, err := mongo.Connect(options.Client().ApplyURI(uri))
	require.NoError(t, err)
	defer func() { _ = db.Disconnect(ctx) }()
	res, err := db.Database(dbName(t.Name())).Collection("tickets").
		UpdateOne(ctx, bson.M{"_id": soldOut}, bson.M{"$set": bson.M{"seatingPlanId": ""}})
	require.NoError(t, err)
	require.EqualValues(t, 1, res.ModifiedCount)
	seedDoc(t, client, search.Doc{ID: soldOut, Version: 1, Title: "gala", Price: 10, Category: "COMEDY"})
	refreshIndex(t, searchURL, index)

	type pick struct {
		one  *graph.TicketCategory
		many []graph.TicketCategory
		rest []string
		want []string
	}
	concert, comedy := graph.TicketCategoryConcert, graph.TicketCategoryComedy
	picks := []pick{
		{rest: nil, want: []string{"CONCERT", "SPORTS", "COMEDY", "THEATRE", "FESTIVAL", "OTHER"}},
		{many: []graph.TicketCategory{}, want: []string{"CONCERT", "SPORTS", "COMEDY", "THEATRE", "FESTIVAL", "OTHER"}},
		{many: []graph.TicketCategory{concert, comedy}, rest: []string{"CONCERT", "COMEDY"}, want: []string{"CONCERT", "COMEDY"}},
		{one: &concert, many: []graph.TicketCategory{comedy}, rest: []string{"CONCERT", "COMEDY"}, want: []string{"CONCERT", "COMEDY"}},
	}
	for _, category := range all {
		picks = append(picks,
			pick{one: &category, rest: []string{string(category)}, want: []string{string(category)}},
			pick{many: []graph.TicketCategory{category}, rest: []string{string(category)}, want: []string{string(category)}})
	}

	for _, backend := range []string{"mongo", "opensearch"} {
		t.Run(backend, func(t *testing.T) {
			svc := service.NewTicketService(repo, nil, zap.NewNop(), service.NewResilientVenueClient(&catalogVenue{}, zap.NewNop()), nil)
			if backend == "opensearch" {
				svc.WithSearchClient(client)
			}
			query := (&graph.Resolver{TicketService: svc, Config: &config.Config{SearchBackend: backend}}).Query()
			rest := handler.NewTicketHandler(svc, zap.NewNop(), nil)
			date, price := graph.TicketSortDate, graph.TicketSortPrice
			type variant struct {
				pick          pick
				availableOnly bool
			}
			var runs []variant
			for _, p := range picks {
				runs = append(runs, variant{p, true}, variant{p, false})
			}
			// An empty term is browsing; an empty order is relevance when searching.
			for _, term := range []string{"", "gala"} {
				for _, order := range []*graph.TicketSort{nil, &date, &price} {
					for _, run := range runs {
						p, availableOnly := run.pick, run.availableOnly
						want := p.want
						if !availableOnly && slices.Contains(want, "COMEDY") {
							want = append(slices.Clone(want), soldOut)
						}
						filter := &graph.TicketFilter{AvailableOnly: &availableOnly, Category: p.one, Categories: p.many, Sort: order}
						params := url.Values{"available": {strconv.FormatBool(availableOnly)}}
						if term != "" {
							filter.Search = &term
							params.Set("search", term)
						}
						if order != nil {
							params.Set("sort", strings.ToLower(string(*order)))
						}
						if len(p.rest) > 0 {
							params.Set("category", strings.Join(p.rest, ","))
						}

						page, err := query.TicketsConnection(ctx, filter, nil, nil)
						require.NoError(t, err)
						var got []string
						for _, edge := range page.Edges {
							got = append(got, edge.Node.ID)
						}
						require.ElementsMatch(t, want, got, "GraphQL %v", params)

						rec := httptest.NewRecorder()
						req := httptest.NewRequest(http.MethodGet, "/api/tickets?"+params.Encode(), http.NoBody)
						require.NoError(t, rest.List(echo.New().NewContext(req, rec)))
						require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
						var list []struct{ ID, Category string }
						require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
						got = nil
						for _, row := range list {
							got = append(got, row.ID)
							require.Equal(t, strings.TrimSuffix(row.ID, "-SOLD-OUT"), row.Category)
						}
						require.ElementsMatch(t, want, got, "REST %v", params)
					}
				}
			}
		})
	}
}
