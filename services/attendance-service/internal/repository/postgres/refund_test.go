package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/acme/attendance-service/internal/kafka"
	"github.com/acme/attendance-service/internal/qr"
	"github.com/acme/attendance-service/internal/repository"
	"github.com/acme/attendance-service/internal/service"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type recipient string

func (r recipient) LookupUserIDByEmail(context.Context, string, string, string) (string, error) {
	return string(r), nil
}

type refundFixture struct {
	*CredentialRepo
	kafka.OrderCompletedData
	issuer        *service.IssuanceService
	scan          service.ScanService
	passes        service.AttendanceService
	friend, staff string
}

func newRefundFixture(t *testing.T, pool *pgxpool.Pool) *refundFixture {
	repo := NewCredentialRepo(pool)
	gen := qr.NewGenerator("refund-test")
	friend := uuid.NewString()
	f := &refundFixture{
		CredentialRepo:     repo,
		OrderCompletedData: kafka.OrderCompletedData{OrderID: uuid.NewString(), TicketID: uuid.NewString(), UserID: uuid.NewString(), Quantity: 1},
		issuer:             service.NewIssuanceService(repo, gen, 0, zap.NewNop()),
		scan:               service.NewScanService(repo, NewScanRepo(pool), gen, zap.NewNop()),
		passes:             service.NewAttendanceServiceWithLookups(repo, nil, nil, nil, recipient(friend)),
		friend:             friend, staff: uuid.NewString(),
	}
	t.Cleanup(func() {
		for _, q := range []string{
			"DELETE FROM outbox WHERE id IN (SELECT id FROM admission_credentials WHERE order_id=$1)",
			"DELETE FROM outbox WHERE partition_key=$1::uuid::text",
			"DELETE FROM scan_events WHERE credential_id IN (SELECT id FROM admission_credentials WHERE order_id=$1)",
			"DELETE FROM admission_credentials WHERE order_id=$1",
			"DELETE FROM refunded_orders WHERE order_id=$1",
		} {
			_, err := pool.Exec(context.Background(), q, f.OrderID)
			require.NoError(t, err)
		}
	})
	return f
}

func (f *refundFixture) complete() error {
	return f.issuer.OnOrderCompleted(context.Background(), f.OrderCompletedData)
}

func (f *refundFixture) refund() error {
	return f.RefundOrder(context.Background(), f.OrderID, service.PassesRevokedNotice)
}

func (f *refundFixture) rows(t *testing.T) []*repository.AdmissionCredential {
	t.Helper()
	rows, err := f.ListForHolder(context.Background(), f.TicketID, &f.OrderID, f.UserID)
	require.NoError(t, err)
	return rows
}

// C and R occur twice each. Swapping identical deliveries gives the same
// history. Exercise all 7!/(2!*2!) distinct rows against the real service.
func TestRefundPermutations(t *testing.T) {
	pool := requireTestPool(t)
	ctx := context.Background()
	var cases []string
	var visit func(string, string)
	visit = func(prefix, left string) {
		if left == "" {
			cases = append(cases, prefix)
			return
		}
		for i := range left {
			if i == 0 || left[i] != left[i-1] {
				visit(prefix+left[i:i+1], left[:i]+left[i+1:])
			}
		}
	}
	visit("", "CCRRSOA")
	require.Len(t, cases, 1260)
	for _, history := range cases {
		t.Run(history, func(t *testing.T) {
			f := newRefundFixture(t, pool)
			var state repository.CredentialStatus
			holder := f.UserID
			refunded, pending := false, false
			passID, transferID, token := uuid.NewString(), uuid.NewString(), "no pass"
			for _, op := range history {
				switch op {
				case 'C':
					require.NoError(t, f.complete())
					if !refunded && state == "" {
						state = repository.CredentialStatusIssued
					}
				case 'R':
					require.NoError(t, f.refund())
					refunded, pending = true, false
					if state == repository.CredentialStatusIssued {
						state = repository.CredentialStatusRevoked
					}
				case 'S':
					out, err := f.scan.CheckIn(ctx, token, f.TicketID, f.staff, "gate", nil)
					require.NoError(t, err)
					want := service.ScanResultInvalidSignature
					switch state {
					case repository.CredentialStatusIssued:
						want, state, pending = service.ScanResultValid, repository.CredentialStatusUsed, false
					case repository.CredentialStatusRevoked:
						want = service.ScanResultRevoked
					}
					require.Equal(t, want, out.Result)
				case 'O':
					_, tr, err := f.passes.TransferAdmissionCredential(ctx, passID, holder, "friend@example.com", "")
					if state == repository.CredentialStatusIssued {
						require.NoError(t, err)
						pending, transferID = true, tr.ID
					} else {
						require.Error(t, err)
					}
				case 'A':
					_, err := f.passes.AcceptTransfer(ctx, transferID, f.friend)
					if pending {
						require.NoError(t, err)
						holder, pending = f.friend, false
					} else {
						require.Error(t, err)
					}
				}
				rows := f.rows(t)
				if state == "" {
					require.Empty(t, rows)
					continue
				}
				require.Len(t, rows, 1)
				pass := rows[0]
				require.Equal(t, state, pass.Status)
				require.Equal(t, holder, *pass.BuyerUserID)
				require.Equal(t, state == repository.CredentialStatusRevoked, pass.RevokedAt != nil)
				require.Equal(t, state == repository.CredentialStatusUsed, pass.UsedAt != nil)
				if token != "no pass" {
					require.Equal(t, passID, pass.ID)
					require.Equal(t, token, *pass.QRToken)
				}
				passID, token = pass.ID, *pass.QRToken
			}
			var issued int
			require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM outbox WHERE topic='attendance.qr.issued' AND payload->'data'->>'orderId'=$1", f.OrderID).Scan(&issued))
			require.Equal(t, len(f.rows(t)), issued)
			used := 0
			if state == repository.CredentialStatusUsed {
				used = 1
			}
			f.requireNotice(t, used, nil, false)
		})
	}
}

func TestRefundMultiplePasses(t *testing.T) {
	pool := requireTestPool(t)
	ctx := context.Background()
	for _, kind := range []string{"GA", "seated"} {
		t.Run(kind, func(t *testing.T) {
			f := newRefundFixture(t, pool)
			f.Quantity = 3
			if kind == "seated" {
				f.SeatIDs = []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}
			}
			require.NoError(t, f.complete())
			rows := f.rows(t)
			require.Len(t, rows, 3)
			_, tr, err := f.passes.TransferAdmissionCredential(ctx, rows[0].ID, f.UserID, "friend@example.com", "")
			require.NoError(t, err)
			_, err = f.passes.AcceptTransfer(ctx, tr.ID, f.friend)
			require.NoError(t, err)
			out, err := f.scan.CheckIn(ctx, *rows[1].QRToken, f.TicketID, f.staff, "gate", nil)
			require.NoError(t, err)
			require.Equal(t, service.ScanResultValid, out.Result)
			used := f.rows(t)[1]
			require.NoError(t, f.RefundOrder(ctx, strings.ToUpper(f.OrderID), service.PassesRevokedNotice))
			var usedSeats []string
			if kind == "seated" {
				usedSeats = []string{seatOf(used)}
			}
			f.requireNotice(t, 1, usedSeats, false)
			after := f.rows(t)
			require.Equal(t, used, after[1])
			require.Equal(t, f.staff, *used.UsedByUserID)
			for _, i := range []int{0, 2} {
				pass := after[i]
				require.Equal(t, repository.CredentialStatusRevoked, pass.Status)
				held, err := f.passes.ListAdmissionPasses(ctx, f.TicketID, &f.OrderID, *pass.BuyerUserID)
				require.NoError(t, err)
				require.Equal(t, repository.CredentialStatusRevoked, held.Passes[len(held.Passes)-1].Credential.Status)
				check, err := f.scan.Validate(ctx, *pass.QRToken, f.TicketID, f.staff, "gate", nil)
				require.NoError(t, err)
				require.Equal(t, service.ScanResultRevoked, check.Result)
				require.Error(t, f.UpdateStatus(ctx, pass.ID, repository.CredentialStatusIssued))
			}
			require.NoError(t, f.refund())
			require.NoError(t, f.complete())
			require.Equal(t, after, f.rows(t))
		})
	}
}

// Queue both statements behind a third transaction. This forces the reads
// leading up to the lock to see the old pass, even when refund wins.
func TestRefundRaces(t *testing.T) {
	pool := requireTestPool(t)
	ctx := context.Background()
	for _, action := range []string{"QR", "staff", "offer", "accept", "complete"} {
		for _, order := range []string{"refund first", "refund last", "simultaneous"} {
			t.Run(action+"/"+order, func(t *testing.T) {
				f := newRefundFixture(t, pool)
				var outcome *service.ScanOutcome
				var act func() error
				if action == "complete" {
					act = f.complete
				} else {
					require.NoError(t, f.complete())
					pass := f.rows(t)[0]
					offer := func() (*repository.AdmissionTransfer, error) {
						_, tr, err := f.passes.TransferAdmissionCredential(ctx, pass.ID, f.UserID, "friend@example.com", "")
						return tr, err
					}
					switch action {
					case "QR", "staff":
						act = func() error {
							var err error
							if action == "QR" {
								outcome, err = f.scan.CheckIn(ctx, *pass.QRToken, f.TicketID, f.staff, "gate", nil)
							} else {
								outcome, err = f.scan.CheckInByBuyer(ctx, f.TicketID, f.UserID, f.staff, "gate", nil, &repository.AttendancePolicy{AllowManualOverride: true})
							}
							return err
						}
					case "offer":
						act = func() error { _, err := offer(); return err }
					case "accept":
						tr, err := offer()
						require.NoError(t, err)
						act = func() error { _, err := f.passes.AcceptTransfer(ctx, tr.ID, f.friend); return err }
					}
				}
				done := make(chan error, 1)
				refunded := make(chan error, 1)
				run := func() { done <- act() }
				refund := func() { refunded <- f.refund() }
				if order == "simultaneous" {
					start := make(chan struct{})
					go func() { <-start; run() }()
					go func() { <-start; refund() }()
					close(start)
				} else {
					tx, err := pool.Begin(ctx)
					require.NoError(t, err)
					defer func() { _ = tx.Rollback(ctx) }()
					lock := "SELECT id FROM admission_credentials WHERE order_id=$1 FOR UPDATE"
					if action == "complete" {
						lock = "SELECT pg_advisory_xact_lock(hashtextextended($1::uuid::text,0))"
					}
					_, err = tx.Exec(ctx, lock, f.OrderID)
					require.NoError(t, err)
					first, second := run, refund
					if order == "refund first" {
						first, second = refund, run
					}
					for i, fn := range []func(){first, second} {
						go fn()
						require.Eventually(t, func() bool {
							var waiting int
							err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'
 AND (query LIKE '%admission_credentials%' OR query LIKE '%pg_advisory_xact_lock%')`).Scan(&waiting)
							return err == nil && waiting == i+1
						}, 5*time.Second, 5*time.Millisecond)
					}
					require.NoError(t, tx.Commit(ctx))
				}
				err := <-done
				require.NoError(t, <-refunded)
				rows := f.rows(t)
				var refundWon bool
				if action == "complete" {
					require.NoError(t, err)
					refundWon = len(rows) == 0
					if !refundWon {
						require.Len(t, rows, 1)
						require.Equal(t, repository.CredentialStatusRevoked, rows[0].Status)
					}
					require.NoError(t, f.complete())
					require.Equal(t, rows, f.rows(t))
				} else {
					require.Len(t, rows, 1)
					pass := rows[0]
					if action == "QR" || action == "staff" {
						require.NoError(t, err)
						refundWon = pass.Status == repository.CredentialStatusRevoked
						want := service.ScanResultValid
						audit := "ADMITTED"
						if refundWon {
							want, audit = service.ScanResultRevoked, "DENIED"
						} else {
							require.Equal(t, repository.CredentialStatusUsed, pass.Status)
						}
						require.Equal(t, want, outcome.Result)
						var recorded string
						require.NoError(t, pool.QueryRow(ctx, "SELECT result FROM scan_events WHERE credential_id=$1", pass.ID).Scan(&recorded))
						require.Equal(t, audit, recorded)
					} else {
						refundWon = err != nil
						require.Equal(t, repository.CredentialStatusRevoked, pass.Status)
						holder := f.UserID
						if action == "accept" && !refundWon {
							holder = f.friend
						}
						require.Equal(t, holder, *pass.BuyerUserID)
						var pending int
						require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM admission_transfers WHERE credential_id=$1 AND state='PENDING'", pass.ID).Scan(&pending))
						require.Zero(t, pending)
					}
				}
				if order != "simultaneous" {
					require.Equal(t, order == "refund first", refundWon)
				}
				// A pass is either listed as used or refused, never neither.
				used := 0
				if (action == "QR" || action == "staff") && !refundWon {
					used = 1
				}
				f.requireNotice(t, used, nil, false)
			})
		}
	}
}

// Interrupt the service after its initial lookup. The queued tests cover
// the later gap inside AcceptTransfer after its second transfer read.
type refundAfterRead struct {
	*CredentialRepo
	refund func() error
}

func (r refundAfterRead) FindTransferByID(ctx context.Context, id string) (*repository.AdmissionTransfer, error) {
	tr, err := r.CredentialRepo.FindTransferByID(ctx, id)
	if err == nil {
		err = r.refund()
	}
	return tr, err
}

func (r refundAfterRead) CreateWithOutbox(ctx context.Context, pass *repository.AdmissionCredential, event *repository.OutboxRow) error {
	if strings.HasSuffix(pass.IssuanceKey, ":unit:1") {
		if err := r.refund(); err != nil {
			return err
		}
	}
	return r.CredentialRepo.CreateWithOutbox(ctx, pass, event)
}

func TestRefundBetweenReads(t *testing.T) {
	pool := requireTestPool(t)
	f := newRefundFixture(t, pool)
	ctx := context.Background()
	require.NoError(t, f.complete())
	pass := f.rows(t)[0]
	_, tr, err := f.passes.TransferAdmissionCredential(ctx, pass.ID, f.UserID, "friend@example.com", "")
	require.NoError(t, err)
	hooked := refundAfterRead{f.CredentialRepo, f.refund}
	svc := service.NewAttendanceServiceWithLookups(hooked, nil, nil, nil, recipient(f.friend))
	_, err = svc.AcceptTransfer(ctx, tr.ID, f.friend)
	require.Error(t, err)
	require.Equal(t, f.UserID, *f.rows(t)[0].BuyerUserID)
	out, err := f.scan.CheckInPass(ctx, pass, f.staff, "gate", nil, &repository.AttendancePolicy{AllowManualOverride: true})
	require.NoError(t, err)
	require.Equal(t, service.ScanResultRevoked, out.Result)

	// A partial order can have an outbox row before the refund. A delayed
	// second insert and the subsequent replay must both stop there.
	g := newRefundFixture(t, pool)
	g.Quantity = 3
	g.issuer = service.NewIssuanceService(refundAfterRead{g.CredentialRepo, g.refund}, qr.NewGenerator("refund-test"), 0, zap.NewNop())
	require.NoError(t, g.complete())
	require.NoError(t, g.complete())
	rows := g.rows(t)
	require.Len(t, rows, 1)
	require.Equal(t, repository.CredentialStatusRevoked, rows[0].Status)
	g.requireNotice(t, 0, nil, false)
}

// Staff check-in and the single-pass view look a pass up by buyer. A refunded
// order must not stand in front of the buyer's other order for the same event.
func TestRefundBesideAnotherOrder(t *testing.T) {
	pool := requireTestPool(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name                 string
		useOlder, refundBoth bool
		status               repository.CredentialStatus
		result               service.ScanResultClass
	}{
		{name: "older unused", status: repository.CredentialStatusIssued, result: service.ScanResultValid},
		{name: "older used", useOlder: true, status: repository.CredentialStatusUsed, result: service.ScanResultAlreadyUsed},
		{name: "both refunded", refundBoth: true, status: repository.CredentialStatusRevoked, result: service.ScanResultRevoked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			older, newer := newRefundFixture(t, pool), newRefundFixture(t, pool)
			newer.TicketID, newer.UserID = older.TicketID, older.UserID
			require.NoError(t, older.complete())
			if tc.useOlder {
				out, err := older.scan.CheckIn(ctx, *older.rows(t)[0].QRToken, older.TicketID, older.staff, "gate", nil)
				require.NoError(t, err)
				require.Equal(t, service.ScanResultValid, out.Result)
			}
			require.NoError(t, newer.complete())
			require.NoError(t, newer.refund())
			// With nothing but revoked passes the newest one still answers.
			want := older.rows(t)[0].ID
			if tc.refundBoth {
				require.NoError(t, older.refund())
				want = newer.rows(t)[0].ID
			}

			shown, err := older.passes.GetAdmissionPassForBuyer(ctx, older.TicketID, nil, older.UserID)
			require.NoError(t, err)
			require.Equal(t, want, shown.ID)
			require.Equal(t, tc.status, shown.Status)

			out, err := older.scan.CheckInByBuyer(ctx, older.TicketID, older.UserID, older.staff, "gate", nil,
				&repository.AttendancePolicy{AllowManualOverride: true})
			require.NoError(t, err)
			require.Equal(t, tc.result, out.Result)
			require.Equal(t, want, out.CredentialID)
		})
	}
}
