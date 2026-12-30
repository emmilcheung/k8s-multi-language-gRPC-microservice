//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/config"
	graph "github.com/acme/ticket-service/internal/graphql"
	"github.com/acme/ticket-service/internal/handler"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/acme/ticket-service/internal/search"
	"github.com/acme/ticket-service/internal/service"
	"github.com/labstack/echo/v4"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/stretchr/testify/require"
	tcmongo "github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.uber.org/zap"
)

// An event without a seating plan leaves the available-only list once it is sold
// out, however its document spells "no plan". Events with a plan stay, because
// venue-service holds their seats.
func TestCatalogSoldOut(t *testing.T) {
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
	db, err := mongo.Connect(options.Client().ApplyURI(uri))
	require.NoError(t, err)
	defer func() { _ = db.Disconnect(ctx) }()
	tickets := db.Database(dbName(t.Name())).Collection("tickets")

	const index = "tickets_sold_out_test"
	deleteTestIndex(t, searchURL, index)
	defer deleteTestIndex(t, searchURL, index)
	client, err := search.NewClient(searchURL, index, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, client.EnsureIndex(ctx))

	venue := &catalogVenue{}
	// The IDs put sold-out events between listed ones, so that pages have to step over them.
	cases := []struct {
		id     string
		sold   int
		plan   string
		change bson.M // applied past the schema, which refuses these shapes today
		listed bool
	}{
		{id: "a-missing-sold-out", sold: 2},
		{id: "b-missing-open", sold: 1, listed: true},
		{id: "c-null-sold-out", sold: 2, change: bson.M{"$set": bson.M{"seatingPlanId": nil}}},
		{id: "d-null-open", sold: 1, change: bson.M{"$set": bson.M{"seatingPlanId": nil}}, listed: true},
		{id: "e-empty-sold-out", sold: 2, change: bson.M{"$set": bson.M{"seatingPlanId": ""}}},
		{id: "f-empty-open", sold: 1, change: bson.M{"$set": bson.M{"seatingPlanId": ""}}, listed: true},
		{id: "g-plan-full", sold: 2, plan: "plan-full", listed: true},
		{id: "h-plan-open", sold: 1, plan: "plan-open", listed: true},
		// Left from before quantities were stored.
		{id: "i-no-sold", change: bson.M{"$unset": bson.M{"sold": ""}}, listed: true},
		{id: "j-no-quantities", change: bson.M{"$unset": bson.M{"sold": "", "quota": "", "reserved": ""}}},
	}
	var all, listed []string
	for _, c := range cases {
		require.NoError(t, repo.Create(ctx, &repository.Ticket{
			ID: c.id, Title: "gala", Price: "10", UserID: "seller", Quota: 2, Sold: c.sold, SeatingPlanID: c.plan,
		}))
		if c.change != nil {
			res, err := tickets.UpdateOne(ctx, bson.M{"_id": c.id}, c.change, options.UpdateOne().SetBypassDocumentValidation(true))
			require.NoError(t, err)
			require.EqualValues(t, 1, res.ModifiedCount, c.id)
		}
		if c.plan != "" {
			venue.offers = append(venue.offers, &venuev1.PlanOffer{PlanId: c.plan, LowestZonePrice: "10"})
		}
		seedDoc(t, client, search.Doc{ID: c.id, Version: 1, Title: "gala", Price: 10})
		all = append(all, c.id)
		if c.listed {
			listed = append(listed, c.id)
		}
	}
	refreshIndex(t, searchURL, index)

	// Hiding the event with no quantities takes nothing from a buyer.
	require.ErrorIs(t, repo.CreateReservation(ctx, &repository.TicketReservation{
		ID: "reservation", TicketID: "j-no-quantities", UserID: "buyer", Quantity: 1,
	}), repository.ErrInsufficientQuota)

	for _, backend := range []string{"mongo", "opensearch"} {
		t.Run(backend, func(t *testing.T) {
			svc := service.NewTicketService(repo, nil, zap.NewNop(), service.NewResilientVenueClient(venue, zap.NewNop()), nil)
			if backend == "opensearch" {
				svc.WithSearchClient(client)
			}
			query := (&graph.Resolver{TicketService: svc, Config: &config.Config{SearchBackend: backend}}).Query()
			rest := handler.NewTicketHandler(svc, zap.NewNop(), nil)
			date, price := graph.TicketSortDate, graph.TicketSortPrice
			for _, available := range []bool{true, false} {
				want := all
				if available {
					want = listed
				}
				// An empty term is browsing; an empty order is relevance when searching.
				for _, term := range []string{"", "gala"} {
					for _, order := range []*graph.TicketSort{nil, &date, &price} {
						for _, size := range []int{1, 3} {
							name := fmt.Sprintf("available=%t search=%q order=%v size=%d", available, term, order, size)

							filter := &graph.TicketFilter{AvailableOnly: &available, Sort: order}
							if term != "" {
								filter.Search = &term
							}
							var got []string
							var after *string
							for page := 0; ; page++ {
								require.Less(t, page, len(cases)+2, "GraphQL walk did not end: "+name)
								res, err := query.TicketsConnection(ctx, filter, &size, after)
								require.NoError(t, err)
								for _, edge := range res.Edges {
									got = append(got, edge.Node.ID)
								}
								if !res.PageInfo.HasNextPage {
									break
								}
								after = res.PageInfo.EndCursor
							}
							slices.Sort(got)
							require.Equal(t, want, got, "GraphQL "+name)

							params := url.Values{"available": {fmt.Sprint(available)}, "search": {term}, "limit": {fmt.Sprint(size)}}
							if order != nil {
								params.Set("sort", strings.ToLower(string(*order)))
							}
							got = nil
							for page := 0; ; page++ {
								require.Less(t, page, len(cases)+2, "REST walk did not end: "+name)
								rec := httptest.NewRecorder()
								req := httptest.NewRequest(http.MethodGet, "/api/tickets?"+params.Encode(), http.NoBody)
								require.NoError(t, rest.List(echo.New().NewContext(req, rec)))
								require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
								var list []struct {
									ID, Cursor string
									CreatedAt  string
								}
								require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
								for _, row := range list {
									got = append(got, row.ID)
								}
								if len(list) < size {
									break
								}
								last := list[len(list)-1]
								cursor := last.Cursor
								if order == nil {
									cursor = restCursor(t, last.CreatedAt, last.ID)
								}
								params.Set("after", cursor)
							}
							slices.Sort(got)
							require.Equal(t, want, got, "REST "+name)
						}
					}
				}
			}
		})
	}
}

// restCursor continues the unordered REST list after a row, as the client does.
func restCursor(t *testing.T, createdAt, id string) string {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, createdAt)
	require.NoError(t, err)
	return fmt.Sprintf("%d:%s", at.UnixMilli(), id)
}
