package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/sony/gobreaker/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
)

const venueServiceReadTimeout = 5 * time.Second

// DialVenueService opens the venue-service connection.
func DialVenueService(addr string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	// The default reconnect delay grows to two minutes, and every call made while
	// it runs fails even though venue-service may be back. One attempt every two
	// seconds or so is no burden on a service that is down.
	reconnect := backoff.DefaultConfig
	reconnect.MaxDelay = 2 * time.Second
	return grpc.NewClient(addr, append([]grpc.DialOption{
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: reconnect, MinConnectTimeout: venueServiceReadTimeout}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(10 * 1024 * 1024)),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                30 * time.Second,
			Timeout:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	}, opts...)...)
}

type offerClient interface {
	ListPlanOffers(context.Context, *venuev1.ListPlanOffersRequest, ...grpc.CallOption) (*venuev1.ListPlanOffersResponse, error)
}

type resilientVenueClient struct {
	offers  *gobreaker.CircuitBreaker[*venuev1.ListPlanOffersResponse]
	client  SeatingPlanLookupClient
	breaker *gobreaker.CircuitBreaker[*venuev1.GetSeatingPlanResponse]
}

func NewResilientVenueClient(client SeatingPlanLookupClient, log *zap.Logger) SeatingPlanLookupClient {
	if client == nil {
		return nil
	}

	settings := gobreaker.Settings{
		Name:        "venue-service",
		Interval:    30 * time.Second,
		Timeout:     15 * time.Second,
		MaxRequests: 1,
		IsSuccessful: func(err error) bool {
			return !shouldCountVenueServiceFailure(err)
		},
		ReadyToTrip: func(counts gobreaker.Counts) bool {
			if counts.Requests < 10 {
				return false
			}
			return float64(counts.TotalFailures)/float64(counts.Requests) >= 0.5
		},
		OnStateChange: func(name string, from gobreaker.State, to gobreaker.State) {
			log.Warn("gRPC circuit breaker state changed",
				zap.String("dependency", name),
				zap.String("from", from.String()),
				zap.String("to", to.String()),
			)
		},
	}

	// Keep a missing offers RPC during rollout from tripping plan lookups.
	offerSettings := settings
	offerSettings.Name = "venue-offers"
	// Price order is refused for as long as this breaker is open, and a trial that
	// comes just before the connection is back costs another full pause.
	offerSettings.Timeout = 2 * time.Second
	return &resilientVenueClient{
		offers:  gobreaker.NewCircuitBreaker[*venuev1.ListPlanOffersResponse](offerSettings),
		client:  client,
		breaker: gobreaker.NewCircuitBreaker[*venuev1.GetSeatingPlanResponse](settings),
	}
}

func shouldCountVenueServiceFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	switch status.Code(err) {
	case codes.InvalidArgument,
		codes.NotFound,
		codes.AlreadyExists,
		codes.PermissionDenied,
		codes.FailedPrecondition,
		codes.OutOfRange,
		codes.Unauthenticated,
		codes.Canceled:
		return false
	default:
		return true
	}
}

func (c *resilientVenueClient) GetSeatingPlan(ctx context.Context, in *venuev1.GetSeatingPlanRequest, opts ...grpc.CallOption) (*venuev1.GetSeatingPlanResponse, error) {
	callCtx, cancel := context.WithTimeout(ctx, venueServiceReadTimeout)
	defer cancel()

	resp, err := c.breaker.Execute(func() (*venuev1.GetSeatingPlanResponse, error) {
		return c.client.GetSeatingPlan(callCtx, in, opts...)
	})
	if err != nil {
		return nil, classifyVenueServiceError(err)
	}
	return resp, nil
}

func classifyVenueServiceError(err error) error {
	switch {
	case errors.Is(err, gobreaker.ErrOpenState), errors.Is(err, gobreaker.ErrTooManyRequests):
		return fmt.Errorf("%w: %v", ErrVenueServiceUnavailable, err)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %v", ErrVenueServiceTimeout, err)
	}

	switch status.Code(err) {
	case codes.DeadlineExceeded:
		return fmt.Errorf("%w: %v", ErrVenueServiceTimeout, err)
	case codes.Unavailable:
		return fmt.Errorf("%w: %v", ErrVenueServiceUnavailable, err)
	default:
		return err
	}
}

func (c *resilientVenueClient) ListPlanOffers(ctx context.Context, req *venuev1.ListPlanOffersRequest, opts ...grpc.CallOption) (*venuev1.ListPlanOffersResponse, error) {
	client, ok := c.client.(offerClient)
	if !ok {
		return nil, ErrVenueServiceUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, venueServiceReadTimeout)
	defer cancel()
	resp, err := c.offers.Execute(func() (*venuev1.ListPlanOffersResponse, error) { return client.ListPlanOffers(ctx, req, opts...) })
	if err != nil {
		return nil, classifyVenueServiceError(err)
	}
	return resp, nil
}
