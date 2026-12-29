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
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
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

// One unreadable stored value may cost its own event a place in price order,
// never the whole page.
func TestCatalogOrder_ShouldKeepThePage_WhenOneRecordIsBad(t *testing.T) {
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
	add := func(t *testing.T, title, id, price, plan string, event *repository.TicketEvent) {
		t.Helper()
		require.NoError(t, repo.Create(ctx, &repository.Ticket{ID: id, Title: title, Price: price, SeatingPlanID: plan, UserID: "seller", Event: event}))
	}
	walk := func(t *testing.T, p repository.PaginationParams) []string {
		t.Helper()
		p.Limit = 1
		var got []string
		for range 50 {
			rows, more, err := svc.OrderedTickets(ctx, p)
			require.NoError(t, err)
			for _, row := range rows {
				got = append(got, row.Ticket.ID)
			}
			if !more {
				return got
			}
			p.After = rows[len(rows)-1].Cursor
		}
		t.Fatalf("walk did not end: %v", got)
		return nil
	}

	t.Run("unreadable price", func(t *testing.T) {
		for i, price := range []string{"-5.00", "90000000000000000.00", "1.23456", "abc", "10\n"} {
			add(t, "prices", fmt.Sprintf("bad%d", i), price, "", nil)
		}
		add(t, "prices", "ok1", "10", "", nil)
		add(t, "prices", "ok2", "12", "", nil)
		add(t, "prices", "zone1", "0", "good", nil)
		add(t, "prices", "zone2", "0", "broken", nil)
		add(t, "prices", "zone3", "-5.00", "base", nil)
		venue.offers = []*venuev1.PlanOffer{{PlanId: "good", LowestZonePrice: "11.00"}, {PlanId: "broken"}, {PlanId: "base", LowestZonePrice: "9.00", SellsAtEventPrice: true}}
		require.Equal(t, []string{"ok1", "zone1", "ok2"}, walk(t, repository.PaginationParams{Sort: "PRICE", Search: "prices"}))
		low, high := 6.0, 100.0
		for _, p := range []repository.PaginationParams{{MaxPrice: &high}, {MinPrice: &low}} {
			p.Search = "prices"
			list, err := repo.FindAll(ctx, p)
			require.NoError(t, err)
			var ids []string
			for _, ticket := range list {
				ids = append(ids, ticket.ID)
			}
			require.Contains(t, ids, "ok1")
			require.NotContains(t, ids, "bad3", "an unreadable price is inside no price range")
		}
	})

	t.Run("price limit with cents", func(t *testing.T) {
		for i := range 3 {
			add(t, "cents", fmt.Sprintf("c%d", i), "19.99", "", nil)
		}
		add(t, "cents", "c3", "0", "cents", nil)
		add(t, "cents", "c4", "20", "", nil)
		venue.offers = []*venuev1.PlanOffer{{PlanId: "cents", LowestZonePrice: "19.99"}}
		bound := 19.99
		require.Equal(t, []string{"c0", "c1", "c2", "c3"}, walk(t, repository.PaginationParams{Sort: "PRICE", Search: "cents", MinPrice: &bound, MaxPrice: &bound}))
	})

	t.Run("price limit against the amount shown", func(t *testing.T) {
		for id, price := range map[string]string{
			"r50.00": "50.004", "r50.01": "50.005", "r25.00": "24.995", "r24.99": "24.994", "r1.01": "1.005", "r1.00": "1.0049", "r19.99": "19.99", "rbad": "-5.00", "rword": "abc",
		} {
			add(t, "shown", id, price, "", nil)
			add(t, "linked", id+"z", price, "plan "+id, nil)
			venue.offers = append(venue.offers, &venuev1.PlanOffer{PlanId: "plan " + id, SellsAtEventPrice: true})
		}
		for _, tc := range []struct {
			low, high float64
			want      []string
		}{
			{26, 50, []string{"r50.00"}},
			{25, 40, []string{"r25.00"}},
			{0, 1, []string{"r1.00"}},
			{1.01, 1.01, []string{"r1.01"}},
			{19.99, 19.99, []string{"r19.99"}},
			{0, 100, []string{"r1.00", "r1.01", "r19.99", "r24.99", "r25.00", "r50.00", "r50.01"}},
		} {
			p := repository.PaginationParams{MinPrice: &tc.low, MaxPrice: &tc.high}
			p.Search = "shown"
			list, err := repo.FindAll(ctx, p)
			require.NoError(t, err)
			var ids []string
			for _, ticket := range list {
				ids = append(ids, ticket.ID)
			}
			require.ElementsMatch(t, tc.want, ids, "relevance %v-%v", tc.low, tc.high)
			p.Sort = "DATE"
			require.ElementsMatch(t, tc.want, walk(t, p), "date %v-%v", tc.low, tc.high)
			p.Sort = "PRICE"
			require.Equal(t, tc.want, walk(t, p), "price %v-%v", tc.low, tc.high)

			p.Search = "linked"
			var linked []string
			for _, id := range tc.want {
				linked = append(linked, id+"z")
			}
			require.Equal(t, linked, walk(t, p), "price of a plan %v-%v", tc.low, tc.high)
			// The other orders leave the price of a plan to the catalog, which reads the plan.
			for _, sort := range []string{"", "DATE"} {
				p.Sort, p.Limit = sort, 100
				list, err = repo.FindAll(ctx, p)
				require.NoError(t, err)
				require.Len(t, list, 9)
			}
		}
	})

	t.Run("bad price that no zone sells at", func(t *testing.T) {
		add(t, "unused", "u1", "10", "", nil)
		add(t, "unused", "u2", "-5.00", "own prices", nil)
		add(t, "unused", "u3", "12", "", nil)
		venue.offers = []*venuev1.PlanOffer{{PlanId: "own prices", LowestZonePrice: "11.00"}}
		require.Equal(t, []string{"u1", "u2", "u3"}, walk(t, repository.PaginationParams{Sort: "PRICE", Search: "unused"}))
	})

	t.Run("price that no order can hold", func(t *testing.T) {
		for id, price := range map[string]string{
			"h0": "20.00", "h1": "9999999999.98", "h2": "9999999999.99", "h3": "9999999999.994", "h4": "000009999999999.9949",
			"x1": "9999999999.995", "x2": "000009999999999.995", "x3": "10000000000.00", "x4": "10000000000.01", "x5": "999999999999999.9999",
		} {
			add(t, "limit", id, price, "", nil)
		}
		add(t, "limit", "h5", "10000000000.00", "own zones", nil)
		add(t, "limit", "x6", "10000000000.00", "event price", nil)
		add(t, "limit", "x7", "10000000000.00", "both", nil)
		venue.offers = []*venuev1.PlanOffer{
			{PlanId: "own zones", LowestZonePrice: "9999999999.99"}, {PlanId: "event price", SellsAtEventPrice: true},
			{PlanId: "both", LowestZonePrice: "9.00", SellsAtEventPrice: true},
		}
		want := []string{"h0", "h1", "h2", "h5", "h3", "h4"}
		p := repository.PaginationParams{Sort: "PRICE", Search: "limit"}
		require.Equal(t, want, walk(t, p))
		low, top := 21.0, 9999999999.99
		p.MinPrice = &low
		require.Equal(t, want[1:], walk(t, p))
		p.MinPrice = &top
		require.Equal(t, want[2:], walk(t, p))
		for _, sort := range []string{"", "DATE"} {
			list, err := repo.FindAll(ctx, repository.PaginationParams{Search: "limit", Sort: sort, MinPrice: &low, Limit: 100})
			require.NoError(t, err)
			for _, ticket := range list {
				require.True(t, ticket.SeatingPlanID != "" || ticket.ID[0] == 'h', "%s in order %q", ticket.ID, sort)
			}
		}
		require.Len(t, walk(t, repository.PaginationParams{Sort: "DATE", Search: "limit"}), 13, "without a price filter every event is listed")

		// Links made before the limit.
		for cursor, rest := range map[string][]string{
			"p1:m:20.00:h0": want[1:], "p1:m:9999999999.99:h2": want[3:], "p1:m:10000000000.00:x3": nil, "p1:m:999999999999999.9999:x5": nil,
		} {
			require.Equal(t, rest, walk(t, repository.PaginationParams{Sort: "PRICE", Search: "limit", After: cursor}), cursor)
		}
	})

	t.Run("event without a stored start", func(t *testing.T) {
		start := time.Now().Add(48 * time.Hour)
		add(t, "starts", "s1", "10", "", &repository.TicketEvent{StartsAt: start})
		add(t, "starts", "s2", "10", "", &repository.TicketEvent{StartsAt: start})
		add(t, "starts", "s3", "10", "", &repository.TicketEvent{})
		add(t, "starts", "s4", "10", "", nil)
		db, err := mongo.Connect(options.Client().ApplyURI(uri))
		require.NoError(t, err)
		defer func() { _ = db.Disconnect(ctx) }()
		res, err := db.Database(dbName("TestCatalogOrder_ShouldKeepThePage_WhenOneRecordIsBad")).Collection("tickets").
			UpdateOne(ctx, bson.M{"_id": "s2"}, bson.M{"$set": bson.M{"event.starts_at": nil}})
		require.NoError(t, err)
		require.EqualValues(t, 1, res.ModifiedCount)
		require.Equal(t, []string{"s1", "s2", "s3", "s4"}, walk(t, repository.PaginationParams{Sort: "DATE", Search: "starts", CatalogAt: time.Now()}))
		undated, err := repo.FindByID(ctx, "s2")
		require.NoError(t, err)
		require.True(t, undated.InCatalogAt(time.Now()), "relevance search must agree with the ordered list")
	})
}
