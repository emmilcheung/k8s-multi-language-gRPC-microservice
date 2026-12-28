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

	graph "github.com/acme/ticket-service/internal/graphql"
	"github.com/acme/ticket-service/internal/handler"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/acme/ticket-service/internal/service"
	"github.com/labstack/echo/v4"
	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/stretchr/testify/require"
	tcmongo "github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

type catalogVenue struct {
	stubVenueClient
	offers []*venuev1.PlanOffer
	err    error
}

func (v *catalogVenue) ListPlanOffers(_ context.Context, _ *venuev1.ListPlanOffersRequest, _ ...grpc.CallOption) (*venuev1.ListPlanOffersResponse, error) {
	return &venuev1.ListPlanOffersResponse{Offers: v.offers}, v.err
}

func TestCatalogOrder(t *testing.T) {
	ctx := context.Background()
	container, err := tcmongo.Run(ctx, "mongo:7")
	require.NoError(t, err)
	defer func() { _ = container.Terminate(ctx) }()
	uri, err := container.ConnectionString(ctx)
	require.NoError(t, err)
	repo, err := repository.NewMongoTicketRepository(ctx, uri, dbName(t.Name()))
	require.NoError(t, err)
	defer func() { _ = repo.Close(ctx) }()
	venue := &catalogVenue{}
	svc := service.NewTicketService(repo, nil, zap.NewNop(), service.NewResilientVenueClient(venue, zap.NewNop()), nil)
	query := (&graph.Resolver{TicketService: svc}).Query()
	rest := handler.NewTicketHandler(svc, zap.NewNop(), nil)
	upcoming := true
	walk := func(order graph.TicketSort, term string, size int) []string {
		t.Helper()
		var after *string
		var got []string
		for range 100 {
			page, err := query.TicketsConnection(ctx, &graph.TicketFilter{UpcomingOnly: &upcoming, Sort: &order, Search: &term}, &size, after)
			require.NoError(t, err)
			path := fmt.Sprintf("/api/tickets?upcoming=true&sort=%s&limit=%d&search=%s", strings.ToLower(string(order)), size, term)
			if after != nil {
				path += "&after=" + url.QueryEscape(*after)
			}
			rec := httptest.NewRecorder()
			require.NoError(t, rest.List(echo.New().NewContext(httptest.NewRequest(http.MethodGet, path, http.NoBody), rec)))
			require.Equal(t, 200, rec.Code, rec.Body.String())
			var list []struct{ ID, Cursor string }
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
			require.Len(t, list, len(page.Edges))
			for i, e := range page.Edges {
				require.Equal(t, e.Node.ID, list[i].ID)
				require.Equal(t, e.Cursor, list[i].Cursor)
				got = append(got, e.Node.ID)
			}
			if !page.PageInfo.HasNextPage {
				return got
			}
			require.Len(t, page.Edges, size)
			after = page.PageInfo.EndCursor
		}
		t.Fatal("walk did not end")
		return nil
	}
	start := time.Now().Add(48 * time.Hour).Truncate(time.Second)
	now := time.Now()
	end := now.Add(time.Hour)
	for i, event := range []*repository.TicketEvent{
		{StartsAt: now.Add(-24 * time.Hour)},
		{StartsAt: now.Add(-24 * time.Hour), EndsAt: &end},
		{StartsAt: now.Add(-time.Hour)},
		nil,
	} {
		require.NoError(t, repo.Create(ctx, &repository.Ticket{ID: fmt.Sprintf("time%d", i), Title: "duration", Price: "10", UserID: "seller", Event: event}))
	}
	for _, order := range []graph.TicketSort{graph.TicketSortDate, graph.TicketSortPrice} {
		require.Equal(t, []string{"time1", "time2", "time3"}, walk(order, "duration", 1))
	}
	term := "duration"
	page, err := query.TicketsConnection(ctx, &graph.TicketFilter{Search: &term}, nil, nil)
	require.NoError(t, err)
	require.Len(t, page.Edges, 4)
	direct, err := query.Ticket(ctx, "time0")
	require.NoError(t, err)
	require.Equal(t, "time0", direct.ID)
	var seeded []*repository.Ticket
	for _, n := range []int{0, 1, 20, 21, 40, 41, 300} {
		for i := len(seeded); i < n; i++ {
			ticket := &repository.Ticket{ID: fmt.Sprintf("d%04d", i), Title: "calendar", Price: "10", UserID: "seller"}
			if i%7 != 0 {
				ticket.Event = &repository.TicketEvent{Title: "calendar", StartsAt: start.Add(time.Duration(10-i%11) * time.Hour)}
			}
			require.NoError(t, repo.Create(ctx, ticket))
			seeded = append(seeded, ticket)
		}
		ordered := slices.Clone(seeded)
		slices.SortStableFunc(ordered, func(a, b *repository.Ticket) int {
			if a.Event == nil && b.Event == nil {
				return 0
			}
			if a.Event == nil {
				return 1
			}
			if b.Event == nil {
				return -1
			}
			return a.Event.StartsAt.Compare(b.Event.StartsAt)
		})
		var want []string
		for _, ticket := range ordered {
			want = append(want, ticket.ID)
		}
		require.Equal(t, want, walk(graph.TicketSortDate, "calendar", 20))
	}
	for _, ticket := range []repository.Ticket{
		{ID: "a", Price: "10.00"}, {ID: "b", Price: "10"}, {ID: "c", Price: "12.5"}, {ID: "d", Price: "12.25"},
		{ID: "e", Price: "0", SeatingPlanID: "floor"}, {ID: "f", Price: "8.25", SeatingPlanID: "mixed"}, {ID: "g", Price: "0", SeatingPlanID: "paused"},
	} {
		ticket.Title = "concert"
		ticket.UserID = "seller"
		require.NoError(t, repo.Create(ctx, &ticket))
	}
	venue.offers = []*venuev1.PlanOffer{{PlanId: "floor", LowestZonePrice: "12.25"}, {PlanId: "mixed", LowestZonePrice: "70.00", SellsAtEventPrice: true}}
	require.Equal(t, []string{"f", "a", "b", "d", "e", "c"}, walk(graph.TicketSortPrice, "concert", 1))
	p := repository.PaginationParams{Sort: "PRICE", Search: "concert", Limit: 1}
	rows, _, err := svc.OrderedTickets(ctx, p)
	require.NoError(t, err)
	p.After = rows[0].Cursor
	venue.offers[1].SellsAtEventPrice = false
	p.Limit = 20
	rows, _, err = svc.OrderedTickets(ctx, p)
	require.NoError(t, err)
	require.Equal(t, "f", rows[len(rows)-1].Ticket.ID, "a changed price can move a previous card past the cursor")
	bound := 12.25
	p.MinPrice, p.MaxPrice = &bound, &bound
	rows, _, err = svc.OrderedTickets(ctx, p)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, "e", rows[1].Ticket.ID)
	venue.err = context.DeadlineExceeded
	_, _, err = svc.OrderedTickets(ctx, p)
	require.ErrorIs(t, err, service.ErrVenueServiceTimeout)
	for i := 0; i < 498; i++ {
		require.NoError(t, repo.Create(ctx, &repository.Ticket{Title: "concert", UserID: "seller", Price: "0", SeatingPlanID: fmt.Sprint(i)}))
	}
	_, _, err = svc.OrderedTickets(ctx, p)
	require.ErrorIs(t, err, service.ErrCatalogLimit)
}
