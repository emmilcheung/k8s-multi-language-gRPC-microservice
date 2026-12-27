package graph

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/acme/attendance-service/internal/repository"
	"github.com/acme/attendance-service/internal/service"
)

func mapCredentialToGQL(c *repository.AdmissionCredential, transfer *repository.AdmissionTransfer) *AdmissionPass {
	ap := &AdmissionPass{
		ID:            c.ID,
		TicketID:      c.TicketID,
		OrderID:       c.OrderID,
		EventID:       c.EventID,
		Status:        CredentialStatus(c.Status),
		IssuedAt:      c.IssuedAt.Format("2006-01-02T15:04:05Z07:00"),
		TransferState: TransferStateNone,
	}
	if c.UsedAt != nil {
		usedAt := c.UsedAt.Format("2006-01-02T15:04:05Z07:00")
		ap.UsedAt = &usedAt
	}
	if c.QRToken != nil {
		ap.QRToken = c.QRToken
	}
	if transfer != nil {
		ap.TransferState = TransferState(transfer.State)
		ap.TransferredTo = transfer.RecipientUserID
		if transfer.AcceptedAt != nil {
			value := transfer.AcceptedAt.Format("2006-01-02T15:04:05Z07:00")
			ap.TransferredAt = &value
		}
		if transfer.RecalledAt != nil {
			value := transfer.RecalledAt.Format("2006-01-02T15:04:05Z07:00")
			ap.TransferredAt = &value
		}
	}
	return ap
}

func mapCredentialToCheckin(c *repository.AdmissionCredential) *EventCheckin {
	checkedInAt := c.IssuedAt.Format("2006-01-02T15:04:05Z07:00")
	if c.UsedAt != nil {
		checkedInAt = c.UsedAt.Format("2006-01-02T15:04:05Z07:00")
	}
	return &EventCheckin{
		ID:          c.ID,
		EventID:     c.EventID,
		TicketID:    c.TicketID,
		OrderID:     c.OrderID,
		UserID:      c.BuyerUserID,
		CheckedInAt: checkedInAt,
		Source:      CheckinSourceQRScan,
	}
}

const (
	maxScanTokenLength = 4096
	maxDeviceIDLength  = 128
	maxUserIDLength    = 128
)

// checkInByBuyer admits a buyer's pass at an event under the event's policy. No
// policy row means manual check-in is off.
func (r *Resolver) checkInByBuyer(ctx context.Context, eventID, buyerUserID, scannerUserID string) (*service.ScanOutcome, error) {
	policy, err := r.Svc.GetAttendancePolicy(ctx, eventID)
	if errors.Is(err, repository.ErrNotFound) {
		policy = nil
	} else if err != nil {
		return nil, err
	}
	return r.ScanSvc.CheckInByBuyer(ctx, eventID, buyerUserID, scannerUserID, "graphql", nil, policy)
}

// scanAccessFailure answers a failed permission check at a check-in. Only a
// refusal becomes an outcome, and it carries nothing about any pass. A check that
// could not be made stays an error, so the scanner reads it as unconfirmed.
func (r *Resolver) scanAccessFailure(ctx context.Context, userID, eventID string, err error) (*ScanCheckInResult, error) {
	if !errors.Is(err, errEventForbidden) {
		return nil, err
	}
	if r.Access != nil {
		r.Access.LogRefusedCheckIn(ctx, userID, eventID)
	}
	return &ScanCheckInResult{Outcome: ScanCheckInOutcomeForbidden}, nil
}

// mapScanCheckIn turns a scan outcome into the GraphQL result. An outcome this
// does not know is an error, so it can never read as an admission.
func mapScanCheckIn(outcome *service.ScanOutcome) (*ScanCheckInResult, error) {
	outcomes := map[service.ScanResultClass]ScanCheckInOutcome{
		service.ScanResultValid:            ScanCheckInOutcomeValid,
		service.ScanResultAlreadyUsed:      ScanCheckInOutcomeAlreadyUsed,
		service.ScanResultRevoked:          ScanCheckInOutcomeRevoked,
		service.ScanResultInvalidSignature: ScanCheckInOutcomeInvalidSignature,
		service.ScanResultWrongEvent:       ScanCheckInOutcomeWrongEvent,
		service.ScanResultNotFound:         ScanCheckInOutcomeNotFound,
		service.ScanResultPolicyBlock:      ScanCheckInOutcomePolicyBlock,
		service.ScanResultPassMoved:        ScanCheckInOutcomePassMoved,
	}
	mapped, ok := outcomes[outcome.Result]
	if !ok {
		return nil, fmt.Errorf("internal: unknown scan outcome")
	}
	result := &ScanCheckInResult{Outcome: mapped}
	if outcome.CredentialID != "" {
		result.CredentialID = &outcome.CredentialID
	}
	return result, nil
}

// sendPass starts a transfer of one of the caller's passes.
func (r *Resolver) sendPass(
	ctx context.Context,
	input TransferAdmissionCredentialInput,
) (*repository.AdmissionCredential, *repository.AdmissionTransfer, error) {
	buyerID := userIDFromContext(ctx)
	if buyerID == "" {
		return nil, nil, fmt.Errorf("unauthorized: buyer identity required")
	}
	recipient := strings.TrimSpace(input.RecipientEmail)
	if recipient == "" {
		return nil, nil, fmt.Errorf("invalid input: recipientEmail is required")
	}
	if uuid.Validate(input.CredentialID) != nil {
		return nil, nil, repository.ErrNotFound
	}
	return r.Svc.TransferAdmissionCredential(ctx, input.CredentialID, buyerID, recipient, userIDSigFromContext(ctx))
}

// sendRefusal names the expected reasons a pass cannot be sent. Anything else is
// a failure and stays an error.
func sendRefusal(err error) (SendPassOutcome, bool) {
	switch {
	// Ahead of the not-found case, which an unknown recipient also matches.
	case errors.Is(err, service.ErrRecipientNotFound):
		return SendPassOutcomeRecipientNotFound, true
	case errors.Is(err, repository.ErrPassUsed):
		return SendPassOutcomeAlreadyUsed, true
	case errors.Is(err, repository.ErrTransferPending):
		return SendPassOutcomeAlreadyPending, true
	case errors.Is(err, repository.ErrPassNotValid):
		return SendPassOutcomeNoLongerValid, true
	case errors.Is(err, repository.ErrNotHolder), errors.Is(err, repository.ErrNotFound):
		return SendPassOutcomeNotHeld, true
	case errors.Is(err, service.ErrSelfTransfer):
		return SendPassOutcomeRecipientIsSelf, true
	}
	return "", false
}

// A display lookup must never change the outcome of a completed check-in.
func (r *Resolver) scanWithPlace(ctx context.Context, eventID string, outcome *service.ScanOutcome) (*ScanCheckInResult, error) {
	result, err := mapScanCheckIn(outcome)
	if err != nil || result.CredentialID == nil || (result.Outcome != ScanCheckInOutcomeValid && result.Outcome != ScanCheckInOutcomeAlreadyUsed) {
		return result, err
	}
	cred, lookupErr := r.Svc.GetAdmissionPassByCredentialID(ctx, *result.CredentialID)
	if lookupErr == nil && cred != nil && cred.EventID == eventID {
		if _, id, ok := strings.Cut(cred.IssuanceKey, ":seat:"); ok && uuid.Validate(id) == nil {
			result.SeatID = &id
		}
	}
	return result, nil
}
