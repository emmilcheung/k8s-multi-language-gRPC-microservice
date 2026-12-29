package service

import (
	"context"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	venuev1 "github.com/org/ticketing/libs/grpc-stubs/go/venue/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type offersServer struct {
	venuev1.UnimplementedVenueServiceServer
}

func (offersServer) ListPlanOffers(context.Context, *venuev1.ListPlanOffersRequest) (*venuev1.ListPlanOffersResponse, error) {
	return &venuev1.ListPlanOffersResponse{}, nil
}

// venueProcess is a venue-service that can be stopped and started again on the
// same address. It counts the connection attempts that reach that address.
type venueProcess struct {
	mu       sync.Mutex
	listener *bufconn.Listener
	server   *grpc.Server
	dials    int
}

func (p *venueProcess) start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.listener, p.server = bufconn.Listen(1<<16), grpc.NewServer()
	venuev1.RegisterVenueServiceServer(p.server, offersServer{})
	go p.server.Serve(p.listener) //nolint:errcheck
}

func (p *venueProcess) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.server.Stop()
	p.listener = nil
}

func (p *venueProcess) dial(ctx context.Context, _ string) (net.Conn, error) {
	p.mu.Lock()
	p.dials++
	listener := p.listener
	p.mu.Unlock()
	if listener == nil {
		return nil, &net.OpError{Op: "dial", Err: net.ErrClosed}
	}
	return listener.DialContext(ctx)
}

// Price order is refused while venue-service is down. Once it is back, shoppers
// must not wait for a long reconnect delay or a long breaker pause to run out.
func TestVenueOffers_ShouldRecoverSoonAfterVenueServiceReturns(t *testing.T) {
	for name, tc := range map[string]struct {
		outage time.Duration
		every  time.Duration
	}{
		"short outage, busy":  {20 * time.Second, 500 * time.Millisecond},
		"short outage, quiet": {20 * time.Second, 4 * time.Second},
		"long outage, busy":   {10 * time.Minute, 500 * time.Millisecond},
		"long outage, quiet":  {10 * time.Minute, 45 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				venue := &venueProcess{}
				venue.start()
				conn, err := DialVenueService("passthrough:///venue",
					grpc.WithTransportCredentials(insecure.NewCredentials()),
					grpc.WithContextDialer(venue.dial))
				require.NoError(t, err)
				defer func() {
					require.NoError(t, conn.Close())
					venue.stop()
				}()
				client := NewResilientVenueClient(venuev1.NewVenueServiceClient(conn), zap.NewNop()).(offerClient)
				ask := func() error {
					_, err := client.ListPlanOffers(t.Context(), &venuev1.ListPlanOffersRequest{})
					return err
				}
				require.NoError(t, ask())

				venue.stop()
				synctest.Wait()
				venue.mu.Lock()
				venue.dials = 0
				venue.mu.Unlock()
				for down := time.Now(); time.Since(down) < tc.outage; time.Sleep(tc.every) {
					require.Error(t, ask())
				}
				venue.mu.Lock()
				dials := venue.dials
				venue.mu.Unlock()
				// The delay stays: a service that is down sees a slow, steady trickle.
				require.LessOrEqual(t, dials, 4+int(tc.outage/time.Second))

				venue.start()
				back := time.Now()
				for ask() != nil {
					require.Less(t, time.Since(back), 6*time.Second, "price order is still refused")
					time.Sleep(250 * time.Millisecond)
				}
				t.Logf("recovered after %s, %d dials while down", time.Since(back), dials)
			})
		})
	}
}

func TestVenueOffers_ShouldKeepTheBreakerWhileVenueServiceIsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &downOffers{}
		client := NewResilientVenueClient(stub, zap.NewNop()).(offerClient)
		for down := time.Now(); time.Since(down) < time.Minute; time.Sleep(100 * time.Millisecond) {
			_, err := client.ListPlanOffers(t.Context(), &venuev1.ListPlanOffersRequest{})
			require.ErrorIs(t, err, ErrVenueServiceUnavailable)
		}
		// 600 requests arrived; ten opened the breaker, then one trial per pause.
		require.LessOrEqual(t, stub.offers, 40)
	})
}
