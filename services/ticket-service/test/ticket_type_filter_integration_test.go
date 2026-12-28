//go:build integration

// Tests ticketsConnection paging and its ticketType filter against a real MongoDB.
package integration_test

import (
	"context"
	"testing"
	"time"

	graph "github.com/acme/ticket-service/internal/graphql"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/acme/ticket-service/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcmongo "github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.uber.org/zap"
)

func TestTicketsConnection_TicketTypeFilterPagesThroughMatchingTickets(t *testing.T) {
	ctx := context.Background()
	mongoContainer, err := tcmongo.Run(ctx, "mongo:7")
	require.NoError(t, err)
	defer func() { _ = mongoContainer.Terminate(ctx) }()
	mongoURI, err := mongoContainer.ConnectionString(ctx)
	require.NoError(t, err)
	repo, err := repository.NewMongoTicketRepository(ctx, mongoURI, dbName(t.Name()))
	require.NoError(t, err)
	defer func() { _ = repo.Close(ctx) }()

	// Created oldest first, so the seated tickets sit behind newer general
	// admission ones and are not on the unfiltered first page.
	for _, stored := range []string{"SEATED_AUTO", "SEATED_MANUAL", "GA", ""} {
		require.NoError(t, repo.Create(ctx, &repository.Ticket{
			Title: "type " + stored, Price: "10.00", UserID: "user-1", Quota: 5, TicketType: stored,
		}))
		time.Sleep(5 * time.Millisecond) // distinct createdAt for a stable order
	}

	svc := service.NewTicketService(repo, &noopPublisher{}, zap.NewNop(), &stubVenueClient{}, &stubSavedEventRepo{})
	query := (&graph.Resolver{TicketService: svc}).Query()

	titles := func(want graph.TicketType) []string {
		var got []string
		first := 1
		var after *string
		for range 5 {
			conn, err := query.TicketsConnection(ctx, &graph.TicketFilter{TicketType: &want}, &first, after)
			require.NoError(t, err)
			for _, e := range conn.Edges {
				got = append(got, e.Node.Title)
			}
			if !conn.PageInfo.HasNextPage {
				return got
			}
			after = conn.PageInfo.EndCursor
		}
		t.Fatal("pagination did not end")
		return nil
	}

	assert.Equal(t, []string{"type SEATED_MANUAL", "type SEATED_AUTO"}, titles(graph.TicketTypeSeated))
	assert.Equal(t, []string{"type ", "type GA"}, titles(graph.TicketTypeGeneralAdmission))
}

func TestTicketsConnection_LargestPageReturnsTheRequestedSize(t *testing.T) {
	ctx := context.Background()
	mongoContainer, err := tcmongo.Run(ctx, "mongo:7")
	require.NoError(t, err)
	defer func() { _ = mongoContainer.Terminate(ctx) }()
	mongoURI, err := mongoContainer.ConnectionString(ctx)
	require.NoError(t, err)
	repo, err := repository.NewMongoTicketRepository(ctx, mongoURI, dbName(t.Name()))
	require.NoError(t, err)
	defer func() { _ = repo.Close(ctx) }()

	const total = 105
	for range total {
		require.NoError(t, repo.Create(ctx, &repository.Ticket{
			Title: "show", Price: "10.00", UserID: "user-1", Quota: 5, TicketType: "GA",
		}))
	}
	svc := service.NewTicketService(repo, &noopPublisher{}, zap.NewNop(), &stubVenueClient{}, &stubSavedEventRepo{})
	query := (&graph.Resolver{TicketService: svc}).Query()

	first := 100
	page, err := query.TicketsConnection(ctx, nil, &first, nil)
	require.NoError(t, err)
	require.Len(t, page.Edges, 100)
	assert.True(t, page.PageInfo.HasNextPage)

	rest, err := query.TicketsConnection(ctx, nil, &first, page.PageInfo.EndCursor)
	require.NoError(t, err)
	assert.False(t, rest.PageInfo.HasNextPage)

	seen := map[string]bool{}
	for _, edge := range append(page.Edges, rest.Edges...) {
		seen[edge.Node.ID] = true
	}
	assert.Len(t, seen, total)
}

func TestTicketsConnection_PriceBandPagesIncludeZoneCandidates(t *testing.T) {
	ctx := context.Background()
	container, err := tcmongo.Run(ctx, "mongo:7")
	require.NoError(t, err)
	defer func() { _ = container.Terminate(ctx) }()
	uri, err := container.ConnectionString(ctx)
	require.NoError(t, err)
	repo, err := repository.NewMongoTicketRepository(ctx, uri, dbName(t.Name()))
	require.NoError(t, err)
	defer func() { _ = repo.Close(ctx) }()

	for _, ticket := range []repository.Ticket{
		{Title: "zones", Price: "0.00", SeatingPlanID: "plan", TicketType: "SEATED_AUTO"},
		{Title: "sections", Price: "0", SeatingPlanID: "seats", TicketType: "SEATED_MANUAL"},
		{Title: "plain", Price: "60.00", TicketType: "GA"},
		{Title: "free", Price: "0.00", TicketType: "GA"},
		{Title: "repriced", Price: "125.00", SeatingPlanID: "edited", TicketType: "SEATED_MANUAL"},
		{Title: "expensive", Price: "120.00", TicketType: "GA"},
	} {
		ticket.UserID = "organizer"
		require.NoError(t, repo.Create(ctx, &ticket))
	}
	svc := service.NewTicketService(repo, &noopPublisher{}, zap.NewNop(), &stubVenueClient{}, &stubSavedEventRepo{})
	query := (&graph.Resolver{TicketService: svc}).Query()
	low, high, first := 50, 100, 1
	var after *string
	var titles []string
	for range 4 {
		page, err := query.TicketsConnection(ctx, &graph.TicketFilter{MinPrice: &low, MaxPrice: &high}, &first, after)
		require.NoError(t, err)
		require.Len(t, page.Edges, 1)
		titles = append(titles, page.Edges[0].Node.Title)
		after = page.PageInfo.EndCursor
		assert.Equal(t, len(titles) < 4, page.PageInfo.HasNextPage)
	}
	assert.ElementsMatch(t, []string{"zones", "sections", "plain", "repriced"}, titles)
}
