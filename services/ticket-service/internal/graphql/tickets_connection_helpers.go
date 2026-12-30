package graph

import (
	"context"
	"fmt"
	"time"

	"github.com/acme/ticket-service/internal/repository"
)

// Helpers for the ticketsConnection resolver live here, not in
// schema.resolvers.go, because gqlgen comments out any non-resolver code it
// finds in that file when it regenerates.

// maxRefill caps worst-case OpenSearch fan-out iterations in the refill loop.
const maxRefill = 5

// ticketsConnectionMongo runs the Mongo-backed tickets page and is the fallback
// used by TicketsConnection when OpenSearch is unavailable or not configured.
// It observes search_query_duration_seconds{backend="mongo"} when SearchMetrics is wired.
func (r *queryResolver) ticketsConnectionMongo(ctx context.Context, filter *TicketFilter, limit int, cursorIn string) (*TicketConnection, error) {
	if r.SearchMetrics != nil {
		t0 := time.Now()
		defer func() { r.SearchMetrics.QueryDuration.WithLabelValues("mongo").Observe(time.Since(t0).Seconds()) }()
	}
	params := catalogParams(filter, limit+1, cursorIn)
	tickets, err := r.TicketService.ListTickets(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("ticketsConnection: %w", err)
	}

	hasNext := len(tickets) > limit
	if hasNext {
		tickets = tickets[:limit]
	}

	edges := make([]*TicketEdge, len(tickets))
	for i, t := range tickets {
		edges[i] = &TicketEdge{
			Node:   mapTicketToGQL(t),
			Cursor: fmt.Sprintf("%d:%s", t.CreatedAt.UnixMilli(), t.ID),
		}
	}

	var endCursor *string
	if len(edges) > 0 {
		c := edges[len(edges)-1].Cursor
		endCursor = &c
	}

	return &TicketConnection{
		Edges:    edges,
		PageInfo: &PageInfo{HasNextPage: hasNext, EndCursor: endCursor},
	}, nil
}

func catalogParams(filter *TicketFilter, limit int, cursorIn string) repository.PaginationParams {
	params := repository.PaginationParams{Limit: limit}
	if cursorIn != "" {
		params.After = cursorIn
	}
	if filter != nil {
		if filter.UpcomingOnly != nil && *filter.UpcomingOnly {
			params.CatalogAt = time.Now().UTC()
		}
		if filter.AvailableOnly != nil {
			params.AvailableOnly = *filter.AvailableOnly
		}
		if filter.Search != nil {
			params.Search = *filter.Search
		}
		if filter.Category != nil {
			params.Categories = append(params.Categories, string(*filter.Category))
		}
		for _, category := range filter.Categories {
			params.Categories = append(params.Categories, string(category))
		}
		if filter.MinPrice != nil {
			minPriceFloat := float64(*filter.MinPrice)
			params.MinPrice = &minPriceFloat
		}
		if filter.MaxPrice != nil {
			maxPriceFloat := float64(*filter.MaxPrice)
			params.MaxPrice = &maxPriceFloat
		}
		if filter.TicketType != nil {
			seated := *filter.TicketType == TicketTypeSeated
			params.Seated = &seated
		}
	}

	return params
}

func (r *queryResolver) orderedConnection(ctx context.Context, filter *TicketFilter, limit int, after string) (*TicketConnection, error) {
	p := catalogParams(filter, limit, after)
	p.Sort = string(*filter.Sort)
	rows, more, err := r.TicketService.OrderedTickets(ctx, p)
	if err != nil {
		return nil, err
	}
	page := &TicketConnection{Edges: make([]*TicketEdge, 0, len(rows)), PageInfo: &PageInfo{HasNextPage: more}}
	for _, row := range rows {
		page.Edges = append(page.Edges, &TicketEdge{Node: mapTicketToGQL(row.Ticket), Cursor: row.Cursor})
		page.PageInfo.EndCursor = &row.Cursor
	}
	return page, nil
}
