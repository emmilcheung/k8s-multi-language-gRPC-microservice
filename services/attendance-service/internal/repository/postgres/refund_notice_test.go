package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acme/attendance-service/internal/repository"
	"github.com/acme/attendance-service/internal/service"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const passesRevokedTopic = "attendance.order.passes_revoked"

// notices returns the data of every refund notice queued for the order.
func (f *refundFixture) notices(t *testing.T) []service.PassesRevokedEventData {
	t.Helper()
	rows, err := f.db.Query(context.Background(),
		"SELECT payload->'data' FROM outbox WHERE partition_key=$1 AND topic=$2", f.OrderID, passesRevokedTopic)
	require.NoError(t, err)
	payloads, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	require.NoError(t, err)
	out := make([]service.PassesRevokedEventData, len(payloads))
	for i, p := range payloads {
		require.NoError(t, json.Unmarshal(p, &out[i]))
	}
	return out
}

func (f *refundFixture) requireNotice(t *testing.T, used int, seats []string, unknown bool) {
	t.Helper()
	got := f.notices(t)
	require.Len(t, got, 1)
	require.Equal(t, f.OrderID, got[0].OrderID)
	require.Equal(t, used, got[0].UsedQuantity)
	require.ElementsMatch(t, seats, got[0].UsedSeatIDs)
	require.Equal(t, unknown, got[0].UsedUnknown)
}

func (f *refundFixture) checkIn(t *testing.T, pass *repository.AdmissionCredential) service.ScanResultClass {
	t.Helper()
	out, err := f.scan.CheckIn(context.Background(), *pass.QRToken, f.TicketID, f.staff, "gate", nil)
	require.NoError(t, err)
	return out.Result
}

func seatOf(pass *repository.AdmissionCredential) string {
	_, seatID, _ := strings.Cut(pass.IssuanceKey, ":seat:")
	return seatID
}

func newSeats(n int) []string {
	seats := make([]string, n)
	for i := range seats {
		seats[i] = uuid.NewString()
	}
	return seats
}

// A place in a priced zone reaches attendance as a seat id, like a numbered
// seat; only ticket-service general admission has none.
func TestRefundNoticeByOrderKind(t *testing.T) {
	pool := requireTestPool(t)
	for _, tc := range []struct {
		name          string
		quantity      int
		seats         int
		use           []int
		transferFirst bool
	}{
		{name: "nothing used", quantity: 2},
		{name: "general admission partly used", quantity: 3, use: []int{0, 2}},
		{name: "general admission all used", quantity: 2, use: []int{0, 1}},
		{name: "seated partly used", quantity: 3, seats: 3, use: []int{1}},
		{name: "priced zone places partly used", quantity: 4, seats: 4, use: []int{0, 3}},
		{name: "used by the recipient of a transfer", quantity: 2, seats: 2, use: []int{0}, transferFirst: true},
		{name: "seatless pass used by the recipient", quantity: 1, use: []int{0}, transferFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newRefundFixture(t, pool)
			f.Quantity = tc.quantity
			f.SeatIDs = newSeats(tc.seats)
			require.NoError(t, f.complete())
			passes := f.rows(t)
			require.Len(t, passes, tc.quantity)
			if tc.transferFirst {
				_, tr, err := f.passes.TransferAdmissionCredential(ctx, passes[0].ID, f.UserID, "friend@example.com", "")
				require.NoError(t, err)
				_, err = f.passes.AcceptTransfer(ctx, tr.ID, f.friend)
				require.NoError(t, err)
				passes = f.rows(t)
				require.Equal(t, f.friend, *passes[0].BuyerUserID)
			}
			var seats []string
			for _, i := range tc.use {
				require.Equal(t, service.ScanResultValid, f.checkIn(t, passes[i]))
				if tc.seats > 0 {
					seats = append(seats, seatOf(passes[i]))
				}
			}

			require.NoError(t, f.refund())

			f.requireNotice(t, len(tc.use), seats, false)
		})
	}
}

// Migration 002 gave passes that existed before it their own id as issuance
// key, which names neither a seat nor a unit.
func TestRefundNoticeOldPasses(t *testing.T) {
	pool := requireTestPool(t)
	for _, used := range []bool{true, false} {
		t.Run(fmt.Sprintf("used=%t", used), func(t *testing.T) {
			f := newRefundFixture(t, pool)
			f.Quantity, f.SeatIDs = 2, newSeats(2)
			require.NoError(t, f.complete())
			passes := f.rows(t)
			_, err := pool.Exec(context.Background(),
				"UPDATE admission_credentials SET issuance_key=id::text WHERE id=$1", passes[0].ID)
			require.NoError(t, err)
			require.Equal(t, service.ScanResultValid, f.checkIn(t, passes[1]))
			quantity := 1
			if used {
				require.Equal(t, service.ScanResultValid, f.checkIn(t, passes[0]))
				quantity = 2
			}

			require.NoError(t, f.refund())

			// The seat that is known is still named beside the unknown one.
			f.requireNotice(t, quantity, []string{seatOf(passes[1])}, used)
		})
	}
}

// Entry is not forgotten: a pass with used_at set stays used whatever its
// status, for the notice as for the lookup payment-service asks.
func TestRefundNoticeCountsRevokedAfterEntry(t *testing.T) {
	pool := requireTestPool(t)
	ctx := context.Background()
	f := newRefundFixture(t, pool)
	f.Quantity, f.SeatIDs = 2, newSeats(2)
	require.NoError(t, f.complete())
	used := f.rows(t)[0]
	require.Equal(t, service.ScanResultValid, f.checkIn(t, used))
	_, err := pool.Exec(ctx, "UPDATE admission_credentials SET status='REVOKED' WHERE id=$1", used.ID)
	require.NoError(t, err)

	require.NoError(t, f.refund())

	f.requireNotice(t, 1, []string{seatOf(used)}, false)
	looked, err := f.OrderHasUsedPass(ctx, f.OrderID)
	require.NoError(t, err)
	require.True(t, looked)
}

func TestRefundNoticeBeforeIssue(t *testing.T) {
	pool := requireTestPool(t)
	f := newRefundFixture(t, pool)
	f.Quantity, f.SeatIDs = 2, newSeats(2)

	require.NoError(t, f.refund())
	require.NoError(t, f.complete())

	require.Empty(t, f.rows(t))
	f.requireNotice(t, 0, nil, false)
}

type published struct {
	topic, key string
	value      []byte
}

type capturePublisher struct {
	orderID string
	err     error
	got     []published
}

// Publish keeps what was sent for one order; other tests share the outbox.
func (p *capturePublisher) Publish(topic string, key, value []byte) error {
	if p.err != nil {
		return p.err
	}
	if string(key) == p.orderID {
		p.got = append(p.got, published{topic, string(key), value})
	}
	return nil
}

func TestRefundNoticePublished(t *testing.T) {
	pool := requireTestPool(t)
	ctx := context.Background()
	f := newRefundFixture(t, pool)
	f.Quantity, f.SeatIDs = 2, newSeats(2)
	require.NoError(t, f.complete())
	used := f.rows(t)[0]
	require.Equal(t, service.ScanResultValid, f.checkIn(t, used))

	before := time.Now().Add(-time.Second)
	require.NoError(t, f.RefundOrder(ctx, strings.ToUpper(f.OrderID), service.PassesRevokedNotice))

	// A record that cannot be delivered stays, and cleanup leaves it alone.
	down := &capturePublisher{orderID: f.OrderID, err: errors.New("broker down")}
	require.Error(t, service.NewOutboxRelay(pool, f.CredentialRepo, down, zap.NewNop()).RunOnce(ctx, 1000))
	_, err := f.DeletePublishedBefore(ctx, time.Now().Add(time.Hour), 1000)
	require.NoError(t, err)
	require.Len(t, f.notices(t), 1)

	sent := &capturePublisher{orderID: f.OrderID}
	require.NoError(t, service.NewOutboxRelay(pool, f.CredentialRepo, sent, zap.NewNop()).RunOnce(ctx, 1000))
	require.Len(t, sent.got, 1)
	require.Equal(t, passesRevokedTopic, sent.got[0].topic)
	require.Equal(t, f.OrderID, sent.got[0].key)

	var envelope struct {
		ID   uuid.UUID `json:"id"`
		Time time.Time `json:"time"`
	}
	require.NoError(t, json.Unmarshal(sent.got[0].value, &envelope))
	require.WithinRange(t, envelope.Time, before, time.Now().Add(time.Second))
	require.JSONEq(t, fmt.Sprintf(`{
		"specversion": "1.0",
		"type": "attendance.order.passes_revoked",
		"source": "attendance-service",
		"id": %q,
		"time": %q,
		"datacontenttype": "application/json",
		"data": {"orderId": %q, "usedQuantity": 1, "usedSeatIds": [%q], "usedUnknown": false}
	}`, envelope.ID, envelope.Time.Format(time.RFC3339Nano), f.OrderID, seatOf(used)), string(sent.got[0].value))

	// A repeated refund adds nothing, even once the sent record is cleaned up.
	_, err = f.DeletePublishedBefore(ctx, time.Now().Add(time.Hour), 1000)
	require.NoError(t, err)
	require.NoError(t, f.refund())
	require.Empty(t, f.notices(t))
}

func TestRefundNoticeRepeated(t *testing.T) {
	pool := requireTestPool(t)
	f := newRefundFixture(t, pool)
	require.NoError(t, f.complete())
	start := make(chan struct{})
	errs := make(chan error, 8)
	var wg sync.WaitGroup
	for range cap(errs) {
		wg.Go(func() {
			<-start
			errs <- f.refund()
		})
	}
	close(start)
	wg.Wait()
	for range cap(errs) {
		require.NoError(t, <-errs)
	}
	require.NoError(t, f.refund())
	f.requireNotice(t, 0, nil, false)
}

// waitForBlocked waits until n statements on the test tables wait for a lock.
func waitForBlocked(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting int
		err := pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock'
			  AND (query LIKE '%admission_%' OR query LIKE '%INSERT INTO outbox%')`).Scan(&waiting)
		return err == nil && waiting == n
	}, 5*time.Second, 5*time.Millisecond)
}

// Each case stops one side in the middle of its transaction and starts the
// other, so the order of the two is fixed rather than left to the scheduler.
func TestRefundNoticeScanGaps(t *testing.T) {
	pool := requireTestPool(t)
	ctx := context.Background()

	setup := func(t *testing.T) (*refundFixture, *repository.AdmissionCredential) {
		f := newRefundFixture(t, pool)
		f.Quantity, f.SeatIDs = 2, newSeats(2)
		require.NoError(t, f.complete())
		pass := f.rows(t)[0]
		_, _, err := f.passes.TransferAdmissionCredential(ctx, pass.ID, f.UserID, "friend@example.com", "")
		require.NoError(t, err)
		return f, pass
	}
	hold := func(t *testing.T, sql string, args ...any) (release func()) {
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(ctx, sql, args...)
		require.NoError(t, err)
		return func() { require.NoError(t, tx.Rollback(ctx)) }
	}
	// Both sides write the transfer after the pass, so holding it stops either
	// one with the pass already changed and not yet committed.
	const holdTransfer = "SELECT id FROM admission_transfers WHERE credential_id=$1 FOR UPDATE"

	t.Run("scan has used the pass but not committed", func(t *testing.T) {
		f, pass := setup(t)
		release := hold(t, holdTransfer, pass.ID)
		scanned, refunded := make(chan service.ScanResultClass, 1), make(chan error, 1)
		go func() {
			out, err := f.scan.CheckIn(ctx, *pass.QRToken, f.TicketID, f.staff, "gate", nil)
			if err != nil {
				out = &service.ScanOutcome{}
			}
			scanned <- out.Result
		}()
		waitForBlocked(t, pool, 1)
		go func() { refunded <- f.refund() }()
		waitForBlocked(t, pool, 2)
		require.Empty(t, f.notices(t))
		release()

		require.Equal(t, service.ScanResultValid, <-scanned)
		require.NoError(t, <-refunded)
		f.requireNotice(t, 1, []string{seatOf(pass)}, false)
	})

	for _, gap := range []struct{ name, sql string }{
		{"refund has revoked but not yet listed the used passes", holdTransfer},
		{"refund has listed the used passes but not committed", "LOCK TABLE outbox IN EXCLUSIVE MODE"},
	} {
		t.Run(gap.name, func(t *testing.T) {
			f, pass := setup(t)
			var args []any
			if gap.sql == holdTransfer {
				args = []any{pass.ID}
			}
			release := hold(t, gap.sql, args...)
			scanned, refunded := make(chan service.ScanResultClass, 1), make(chan error, 1)
			go func() { refunded <- f.refund() }()
			waitForBlocked(t, pool, 1)
			go func() {
				out, err := f.scan.CheckIn(ctx, *pass.QRToken, f.TicketID, f.staff, "gate", nil)
				if err != nil {
					out = &service.ScanOutcome{}
				}
				scanned <- out.Result
			}()
			waitForBlocked(t, pool, 2)
			require.Empty(t, f.notices(t))
			release()

			require.NoError(t, <-refunded)
			require.Equal(t, service.ScanResultRevoked, <-scanned)
			f.requireNotice(t, 0, nil, false)
		})
	}

	t.Run("refund commits after the scan read the pass", func(t *testing.T) {
		f, pass := setup(t)
		// pass still says ISSUED, as a scan that looked it up earlier would.
		require.NoError(t, f.refund())
		out, err := f.scan.CheckInPass(ctx, pass, f.staff, "gate", nil, &repository.AttendancePolicy{AllowManualOverride: true})
		require.NoError(t, err)
		require.Equal(t, service.ScanResultRevoked, out.Result)
		f.requireNotice(t, 0, nil, false)
	})
}

func TestRefundNoticeWriteFailure(t *testing.T) {
	pool := requireTestPool(t)
	ctx := context.Background()
	f := newRefundFixture(t, pool)
	require.NoError(t, f.complete())
	pass := f.rows(t)[0]
	_, tr, err := f.passes.TransferAdmissionCredential(ctx, pass.ID, f.UserID, "friend@example.com", "")
	require.NoError(t, err)

	// Refuses this order's outbox writes only, inside the database.
	suffix := strings.ReplaceAll(f.OrderID, "-", "")
	_, err = pool.Exec(ctx, fmt.Sprintf(`
		CREATE FUNCTION refuse_%[1]s() RETURNS trigger LANGUAGE plpgsql AS
		  $$ BEGIN RAISE EXCEPTION 'outbox write refused'; END $$;
		CREATE TRIGGER refuse_%[1]s BEFORE INSERT ON outbox
		  FOR EACH ROW WHEN (NEW.partition_key = '%[2]s') EXECUTE FUNCTION refuse_%[1]s();`, suffix, f.OrderID))
	require.NoError(t, err)
	drop := func() {
		_, err := pool.Exec(ctx, fmt.Sprintf("DROP FUNCTION IF EXISTS refuse_%s() CASCADE", suffix))
		require.NoError(t, err)
	}
	t.Cleanup(drop)

	require.ErrorContains(t, f.refund(), "outbox write refused")

	require.Equal(t, repository.CredentialStatusIssued, f.rows(t)[0].Status)
	var refunds int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM refunded_orders WHERE order_id=$1", f.OrderID).Scan(&refunds))
	require.Zero(t, refunds)
	transfer, err := f.FindTransferByID(ctx, tr.ID)
	require.NoError(t, err)
	require.Equal(t, repository.TransferStatePending, transfer.State)
	require.Empty(t, f.notices(t))

	drop()
	require.NoError(t, f.refund())
	require.Equal(t, repository.CredentialStatusRevoked, f.rows(t)[0].Status)
	f.requireNotice(t, 0, nil, false)
}
