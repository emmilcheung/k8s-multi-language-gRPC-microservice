package test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	accountsv1 "github.com/org/ticketing/libs/grpc-stubs/go/accounts/v1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/acme/attendance-service/internal/authz"
	"github.com/acme/attendance-service/internal/handler"
	"github.com/acme/attendance-service/internal/middleware"
	"github.com/acme/attendance-service/internal/qr"
	"github.com/acme/attendance-service/internal/repository"
	"github.com/acme/attendance-service/internal/service"
	"github.com/labstack/echo/v4"
)

// These tests drive POST /scan/check-in through the real handler, the real
// OrganizerAccess, the real authz.Client and the real scan service. Only the
// edges are faked: the accounts gRPC server (a fixture that follows the
// permission table in user-service permissions.ts and the proto contract),
// ticket-service, and the repositories. The table itself is covered against
// the real evaluator in user-service's permissions.spec.ts.

const checkInSigningKey = "test-signing-key-that-is-at-least-32-characters"

// fakeAccounts answers CheckPermission like user-service does for
// attendance.scan: account members by role, door staff only on their events,
// everyone else NOT_MEMBER. It records every request it receives.
type fakeAccounts struct {
	accountsv1.AccountsServiceClient
	members map[string]fakeMember
	seen    []*accountsv1.CheckPermissionRequest
}

type fakeMember struct {
	accountID string
	role      string
	events    []string // door staff limit; empty means every event
}

func (f *fakeAccounts) CheckPermission(_ context.Context, in *accountsv1.CheckPermissionRequest, _ ...grpc.CallOption) (*accountsv1.CheckPermissionResponse, error) {
	f.seen = append(f.seen, in)
	deny := func(r accountsv1.ReasonCode) (*accountsv1.CheckPermissionResponse, error) {
		return &accountsv1.CheckPermissionResponse{Allowed: false, ReasonCode: r}, nil
	}
	m, ok := f.members[in.GetUserId()]
	if !ok || m.accountID != in.GetAccountId() {
		return deny(accountsv1.ReasonCode_REASON_CODE_NOT_MEMBER)
	}
	switch m.role {
	case "OWNER", "ADMIN", "EVENT_MANAGER":
	case "DOOR_STAFF":
		if len(m.events) > 0 && !slices.Contains(m.events, in.GetEventId()) {
			return deny(accountsv1.ReasonCode_REASON_CODE_OUT_OF_SCOPE)
		}
	default:
		return deny(accountsv1.ReasonCode_REASON_CODE_ROLE_LACKS_PERMISSION)
	}
	return &accountsv1.CheckPermissionResponse{Allowed: true}, nil
}

// checkInCreds holds one credential per event and counts consumption.
type checkInCreds struct {
	repository.CredentialRepository
	creds    map[string]*repository.AdmissionCredential
	consumed int
}

func (c *checkInCreds) FindByID(_ context.Context, id string) (*repository.AdmissionCredential, error) {
	if cr, ok := c.creds[id]; ok {
		return cr, nil
	}
	return nil, repository.ErrNotFound
}

func (c *checkInCreds) ConsumeIssued(_ context.Context, id string, usedAt time.Time, scanner, device, _ string) (*repository.AdmissionCredential, bool, error) {
	cr, ok := c.creds[id]
	if !ok {
		return nil, false, repository.ErrNotFound
	}
	if cr.Status != repository.CredentialStatusIssued {
		return cr, false, nil
	}
	cr.Status, cr.UsedAt, cr.UsedByUserID, cr.UsedByDeviceID = repository.CredentialStatusUsed, &usedAt, &scanner, &device
	c.consumed++
	return cr, true, nil
}

type recordingScans struct{ events []*repository.ScanEvent }

func (r *recordingScans) Create(_ context.Context, ev *repository.ScanEvent) error {
	r.events = append(r.events, ev)
	return nil
}

func (r *recordingScans) SummarizeByEventID(_ context.Context, id string) (*repository.AttendanceSummary, error) {
	return &repository.AttendanceSummary{EventID: id}, nil
}

type checkInRig struct {
	accounts *fakeAccounts
	creds    *checkInCreds
	scans    *recordingScans
	handler  *handler.ScanHandler
	tokens   map[string]string // event id -> signed token for that event's valid, unused ticket
}

func newCheckInRig(t *testing.T, mode authz.Mode, members map[string]fakeMember) *checkInRig {
	t.Helper()
	gen := qr.NewGenerator(checkInSigningKey)
	rig := &checkInRig{
		accounts: &fakeAccounts{members: members},
		creds:    &checkInCreds{creds: map[string]*repository.AdmissionCredential{}},
		scans:    &recordingScans{},
		tokens:   map[string]string{},
	}
	for _, ev := range []string{eventOne, eventTwo} {
		credID := "cred-" + ev
		rig.creds.creds[credID] = &repository.AdmissionCredential{
			ID: credID, TicketID: ev, EventID: ev, TokenVersion: 1, Status: repository.CredentialStatusIssued,
		}
		tok, err := gen.Generate(qr.Claims{
			V: 1, CredentialID: credID, TicketID: ev, EventID: ev, TokenVersion: 1,
			IssuedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour),
		})
		require.NoError(t, err)
		rig.tokens[ev] = tok
	}
	client := authz.New(mode, rig.accounts, zap.NewNop())
	access := service.NewOrganizerAccess(client, mode, accountTickets{}, tokenEvents{}, nil, nil, zap.NewNop())
	policy := &stubPolicyRepo{policy: &repository.AttendancePolicy{RequireQRForEntry: true}}
	rig.handler = handler.NewScanHandler(
		service.NewScanService(rig.creds, rig.scans, gen, zap.NewNop()),
		service.NewAttendanceService(nil, policy, nil), zap.NewNop(),
	).WithAccess(access)
	return rig
}

func (r *checkInRig) checkIn(user, eventID string) *httptest.ResponseRecorder {
	body := `{"token":"` + r.tokens[eventID] + `","eventId":"` + eventID + `","deviceId":"d"}`
	req := httptest.NewRequest(http.MethodPost, "/api/attendance/scan/check-in", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Organizer-Account", orgAccount)
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(req, rec)
	c.Set(middleware.ContextKeyUserID, user)
	_ = r.handler.CheckIn(c)
	return rec
}

func (r *checkInRig) assertNothingWritten(t *testing.T) {
	t.Helper()
	assert.Empty(t, r.scans.events, "a refused check-in must write no scan record")
	assert.Zero(t, r.creds.consumed, "a refused check-in must not consume a ticket")
	for id, cr := range r.creds.creds {
		assert.Equal(t, repository.CredentialStatusIssued, cr.Status, "ticket %s must stay unused", id)
	}
}

// disagreements reads attendance_authz_disagreements_total from the default registry.
func disagreements(t *testing.T, old, new string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != "attendance_authz_disagreements_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["permission"] == service.PermAttendanceScan && labels["old"] == old && labels["new"] == new {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

var doorOnEventOne = map[string]fakeMember{
	"door": {accountID: orgAccount, role: "DOOR_STAFF", events: []string{eventOne}},
}

func TestCheckIn_On_DoorStaffAssignedToEventOneAdmitsOneValidTicketWithExactlyOneRecord(t *testing.T) {
	rig := newCheckInRig(t, authz.ModeOn, doorOnEventOne)

	rec := rig.checkIn("door", eventOne)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"result":"valid"`)
	require.Len(t, rig.scans.events, 1, "exactly one attendance record")
	assert.Equal(t, repository.ScanResultAdmitted, rig.scans.events[0].Result)
	assert.Equal(t, eventOne, rig.scans.events[0].EventID)
	assert.Equal(t, "door", rig.scans.events[0].ScannerUserID)
	assert.Equal(t, 1, rig.creds.consumed)
	assert.Equal(t, repository.CredentialStatusUsed, rig.creds.creds["cred-"+eventOne].Status)
	assert.Equal(t, repository.CredentialStatusIssued, rig.creds.creds["cred-"+eventTwo].Status, "the other event's ticket is untouched")

	require.Len(t, rig.accounts.seen, 1, "one permission question per check-in")
	q := rig.accounts.seen[0]
	assert.Equal(t, "door", q.GetUserId())
	assert.Equal(t, service.PermAttendanceScan, q.GetPermission())
	assert.Equal(t, orgAccount, q.GetAccountId(), "the account comes from the event's owner, matching the selector")
	assert.Equal(t, eventOne, q.GetEventId())
	assert.Empty(t, q.GetVenueId())
}

func TestCheckIn_On_SameDoorStaffIsRefusedForEventTwoInTheSameAccountAndNothingIsWritten(t *testing.T) {
	rig := newCheckInRig(t, authz.ModeOn, doorOnEventOne)

	rec := rig.checkIn("door", eventTwo)

	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	rig.assertNothingWritten(t)
	require.Len(t, rig.accounts.seen, 1)
	assert.Equal(t, orgAccount, rig.accounts.seen[0].GetAccountId())
	assert.Equal(t, eventTwo, rig.accounts.seen[0].GetEventId(), "the scanned event, not the assigned one, reaches authorization")
}

func TestCheckIn_On_ANonMemberIsRefusedForEventOneAndNothingIsWritten(t *testing.T) {
	rig := newCheckInRig(t, authz.ModeOn, doorOnEventOne)

	rec := rig.checkIn("stranger", eventOne)

	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	rig.assertNothingWritten(t)
	require.Len(t, rig.accounts.seen, 1)
	assert.Equal(t, "stranger", rig.accounts.seen[0].GetUserId())
	assert.Equal(t, orgAccount, rig.accounts.seen[0].GetAccountId())
	assert.Equal(t, eventOne, rig.accounts.seen[0].GetEventId())
}

func TestCheckIn_Log_AuthzWouldDenyButOwnerCheckAllows_CheckInStillAdmitsAndCountsTheDisagreement(t *testing.T) {
	rig := newCheckInRig(t, authz.ModeLog, doorOnEventOne)
	before := disagreements(t, "allow", "deny")

	// "creator" owns the ticket (legacy allows) but is no team member (authz denies).
	rec := rig.checkIn("creator", eventOne)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Len(t, rig.scans.events, 1, "legacy outcome preserved: the check-in is recorded")
	assert.Equal(t, 1, rig.creds.consumed)
	assert.Equal(t, before+1, disagreements(t, "allow", "deny"))
	require.Len(t, rig.accounts.seen, 1)
	assert.Equal(t, orgAccount, rig.accounts.seen[0].GetAccountId())
	assert.Equal(t, eventOne, rig.accounts.seen[0].GetEventId())
}

func TestCheckIn_Log_AuthzWouldAllowButOwnerCheckDenies_CheckInStillRefusedAndCountsTheDisagreement(t *testing.T) {
	rig := newCheckInRig(t, authz.ModeLog, doorOnEventOne)
	before := disagreements(t, "deny", "allow")

	// "door" is assigned to event one (authz allows) but did not create the ticket (legacy denies).
	rec := rig.checkIn("door", eventOne)

	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	rig.assertNothingWritten(t)
	assert.Equal(t, before+1, disagreements(t, "deny", "allow"))
}

func TestCheckIn_Log_AgreementCountsNothing(t *testing.T) {
	rig := newCheckInRig(t, authz.ModeLog, map[string]fakeMember{"creator": {accountID: orgAccount, role: "OWNER"}})
	allowDeny, denyAllow := disagreements(t, "allow", "deny"), disagreements(t, "deny", "allow")

	require.Equal(t, http.StatusOK, rig.checkIn("creator", eventOne).Code)

	assert.Equal(t, allowDeny, disagreements(t, "allow", "deny"))
	assert.Equal(t, denyAllow, disagreements(t, "deny", "allow"))
}

func TestCheckIn_Off_KeepsTheOwnerOnlyRuleAndNeverAsksTheAccountsService(t *testing.T) {
	rig := newCheckInRig(t, authz.ModeOff, doorOnEventOne)

	assert.Equal(t, http.StatusForbidden, rig.checkIn("door", eventOne).Code, "assigned door staff is not the creator")
	rig.assertNothingWritten(t)

	require.Equal(t, http.StatusOK, rig.checkIn("creator", eventOne).Code, "the creator is admitted as before")
	assert.Len(t, rig.scans.events, 1)
	assert.Empty(t, rig.accounts.seen, "off mode makes no permission call")
}
