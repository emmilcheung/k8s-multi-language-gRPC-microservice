package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/acme/attendance-service/internal/qr"
	"github.com/acme/attendance-service/internal/repository"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

type ScanResultClass string

const (
	ScanResultValid            ScanResultClass = "valid"
	ScanResultAlreadyUsed      ScanResultClass = "already_used"
	ScanResultRevoked          ScanResultClass = "revoked"
	ScanResultInvalidSignature ScanResultClass = "invalid_signature"
	ScanResultWrongEvent       ScanResultClass = "wrong_event"
	ScanResultNotFound         ScanResultClass = "not_found"
	ScanResultPolicyBlock      ScanResultClass = "policy_block"
	// ScanResultPassMoved: the person named at a manual check-in stopped holding
	// the pass before it could be used.
	ScanResultPassMoved ScanResultClass = "pass_moved"
)

type ScanOutcome struct {
	Result       ScanResultClass
	CredentialID string
	EventID      string
	Status       repository.CredentialStatus
}

type ScanService interface {
	Validate(ctx context.Context, token, eventID, scannerUserID, deviceID string, gateID *string) (*ScanOutcome, error)
	CheckIn(ctx context.Context, token, eventID, scannerUserID, deviceID string, gateID *string) (*ScanOutcome, error)
	// CheckInByBuyer checks in an attendee by buyer user ID (manual fallback).
	// policy is the event's attendance policy; nil means no row exists and defaults to blocked.
	// Returns ErrPolicyBlock when allow_manual_override is false or policy is nil.
	CheckInByBuyer(ctx context.Context, eventID, buyerUserID, scannerUserID, deviceID string, gateID *string, policy *repository.AttendancePolicy) (*ScanOutcome, error)
	// CheckInPass is the manual check-in of a pass the caller has already read.
	// Only that pass can be used, and only while the holder it had when read
	// still has it. A pass read with no holder is not used. Policy as above.
	CheckInPass(ctx context.Context, pass *repository.AdmissionCredential, scannerUserID, deviceID string, gateID *string, policy *repository.AttendancePolicy) (*ScanOutcome, error)
}

type scanService struct {
	credRepo repository.CredentialRepository
	scanRepo repository.ScanEventRepository
	qrGen    *qr.Generator
	log      *zap.Logger
	tracer   trace.Tracer
}

func NewScanService(
	credRepo repository.CredentialRepository,
	scanRepo repository.ScanEventRepository,
	qrGen *qr.Generator,
	log *zap.Logger,
) ScanService {
	return &scanService{
		credRepo: credRepo,
		scanRepo: scanRepo,
		qrGen:    qrGen,
		log:      log,
		tracer:   otel.Tracer("attendance-service.scan"),
	}
}

func (s *scanService) Validate(
	ctx context.Context,
	token, eventID, scannerUserID, deviceID string,
	gateID *string,
) (*ScanOutcome, error) {
	ctx, span := s.tracer.Start(ctx, "attendance.scan.validate")
	defer span.End()
	return s.evaluate(ctx, token, eventID, scannerUserID, deviceID, gateID, false)
}

func (s *scanService) CheckIn(
	ctx context.Context,
	token, eventID, scannerUserID, deviceID string,
	gateID *string,
) (*ScanOutcome, error) {
	ctx, span := s.tracer.Start(ctx, "attendance.scan.checkin")
	defer span.End()
	if eventID == "" {
		return nil, errors.New("scan: check-in requires the event being admitted for")
	}
	return s.evaluate(ctx, token, eventID, scannerUserID, deviceID, gateID, true)
}

func (s *scanService) CheckInByBuyer(
	ctx context.Context,
	eventID, buyerUserID, scannerUserID, deviceID string,
	gateID *string,
	policy *repository.AttendancePolicy,
) (*ScanOutcome, error) {
	ctx, span := s.tracer.Start(ctx, "attendance.scan.checkin_by_buyer")
	defer span.End()
	traceID := trace.SpanContextFromContext(ctx).TraceID().String()

	// Enforce event attendance policy before doing any ticket lookup.
	if outcome, err := s.manualPolicyBlock(ctx, eventID, scannerUserID, deviceID, gateID, policy); err != nil {
		return outcome, err
	}

	cred, err := s.credRepo.FindByTicketAndBuyer(ctx, eventID, buyerUserID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			outcome := &ScanOutcome{
				Result:  ScanResultNotFound,
				EventID: eventID,
			}
			observeScanByMode(true, outcome.Result)
			_ = s.recordManualScan(ctx, "", eventID, scannerUserID, deviceID, gateID, repository.ScanResultInvalidToken)
			s.log.Info("attendance scan result",
				zap.String("result", string(outcome.Result)),
				zap.String("eventId", eventID),
				zap.String("scannerUserId", scannerUserID),
				zap.String("deviceId", deviceID),
				zap.String("traceId", traceID),
			)
			return outcome, nil
		}
		return nil, fmt.Errorf("scan: find credential by buyer: %w", err)
	}

	return s.useHeldPass(ctx, cred, scannerUserID, deviceID, gateID)
}

func (s *scanService) CheckInPass(
	ctx context.Context,
	pass *repository.AdmissionCredential,
	scannerUserID, deviceID string,
	gateID *string,
	policy *repository.AttendancePolicy,
) (*ScanOutcome, error) {
	ctx, span := s.tracer.Start(ctx, "attendance.scan.checkin_pass")
	defer span.End()

	if outcome, err := s.manualPolicyBlock(ctx, pass.EventID, scannerUserID, deviceID, gateID, policy); err != nil {
		return outcome, err
	}
	return s.useHeldPass(ctx, pass, scannerUserID, deviceID, gateID)
}

// manualPolicyBlock refuses a manual check-in the event does not allow. No
// policy row means allow_manual_override = false.
func (s *scanService) manualPolicyBlock(
	ctx context.Context,
	eventID, scannerUserID, deviceID string,
	gateID *string,
	policy *repository.AttendancePolicy,
) (*ScanOutcome, error) {
	if policy != nil && policy.AllowManualOverride {
		return nil, nil
	}
	_ = s.recordManualScan(ctx, "", eventID, scannerUserID, deviceID, gateID, repository.ScanResultPolicyBlock)
	s.log.Info("attendance scan result",
		zap.String("result", string(ScanResultPolicyBlock)),
		zap.String("reason", "policy_block"),
		zap.String("eventId", eventID),
		zap.String("scannerUserId", scannerUserID),
		zap.String("deviceId", deviceID),
		zap.String("traceId", trace.SpanContextFromContext(ctx).TraceID().String()),
	)
	return &ScanOutcome{Result: ScanResultPolicyBlock, EventID: eventID}, ErrPolicyBlock
}

// useHeldPass consumes the pass read for a manual check-in, on the condition
// that the holder on that read still holds it under the row lock. The holder is
// taken from the stored row, never from the request, which may spell the same
// ID differently.
func (s *scanService) useHeldPass(
	ctx context.Context,
	cred *repository.AdmissionCredential,
	scannerUserID, deviceID string,
	gateID *string,
) (*ScanOutcome, error) {
	traceID := trace.SpanContextFromContext(ctx).TraceID().String()

	// A manual check-in admits a person, and this pass names none. Stopping here
	// also keeps an empty holder from reaching ConsumeIssued, which would skip
	// the holder check.
	if cred.BuyerUserID == nil {
		outcome := &ScanOutcome{Result: ScanResultNotFound, EventID: cred.EventID}
		observeScanByMode(true, outcome.Result)
		_ = s.recordManualScan(ctx, cred.ID, cred.EventID, scannerUserID, deviceID, gateID, repository.ScanResultDenied)
		s.log.Info("attendance scan result",
			zap.String("result", string(outcome.Result)),
			zap.String("reason", "no_recorded_buyer"),
			zap.String("eventId", cred.EventID),
			zap.String("scannerUserId", scannerUserID),
			zap.String("deviceId", deviceID),
			zap.String("traceId", traceID),
		)
		return outcome, nil
	}

	switch cred.Status {
	case repository.CredentialStatusRevoked, repository.CredentialStatusExpired:
		outcome := &ScanOutcome{
			Result:       ScanResultRevoked,
			CredentialID: cred.ID,
			EventID:      cred.EventID,
			Status:       cred.Status,
		}
		observeScanByMode(true, outcome.Result)
		_ = s.recordManualScan(ctx, cred.ID, cred.EventID, scannerUserID, deviceID, gateID, repository.ScanResultDenied)
		return outcome, nil
	case repository.CredentialStatusUsed:
		outcome := &ScanOutcome{
			Result:       ScanResultAlreadyUsed,
			CredentialID: cred.ID,
			EventID:      cred.EventID,
			Status:       cred.Status,
		}
		observeScanByMode(true, outcome.Result)
		_ = s.recordManualScan(ctx, cred.ID, cred.EventID, scannerUserID, deviceID, gateID, repository.ScanResultAlreadyUsed)
		return outcome, nil
	}

	consumedCred, consumed, err := s.credRepo.ConsumeIssued(ctx, cred.ID, time.Now().UTC(), scannerUserID, deviceID, *cred.BuyerUserID)
	if errors.Is(err, repository.ErrNotHolder) {
		// Another of their passes is not used in its place: whoever is at the
		// door asks again, and that check-in looks up what they hold then.
		outcome := &ScanOutcome{Result: ScanResultPassMoved, EventID: cred.EventID}
		observeScanByMode(true, outcome.Result)
		_ = s.recordManualScan(ctx, cred.ID, cred.EventID, scannerUserID, deviceID, gateID, repository.ScanResultDenied)
		s.log.Info("attendance scan result",
			zap.String("result", string(outcome.Result)),
			zap.String("eventId", cred.EventID),
			zap.String("scannerUserId", scannerUserID),
			zap.String("deviceId", deviceID),
			zap.String("traceId", traceID),
		)
		return outcome, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan: consume credential by buyer: %w", err)
	}
	if consumed {
		outcome := &ScanOutcome{
			Result:       ScanResultValid,
			CredentialID: consumedCred.ID,
			EventID:      consumedCred.EventID,
			Status:       consumedCred.Status,
		}
		observeScanByMode(true, outcome.Result)
		_ = s.recordManualScan(ctx, consumedCred.ID, consumedCred.EventID, scannerUserID, deviceID, gateID, repository.ScanResultAdmitted)
		return outcome, nil
	}

	result, auditResult := ScanResultAlreadyUsed, repository.ScanResultAlreadyUsed
	if consumedCred.Status == repository.CredentialStatusRevoked {
		result, auditResult = ScanResultRevoked, repository.ScanResultDenied
	}
	outcome := &ScanOutcome{
		Result:       result,
		CredentialID: consumedCred.ID,
		EventID:      consumedCred.EventID,
		Status:       consumedCred.Status,
	}
	observeScanByMode(true, outcome.Result)
	_ = s.recordManualScan(ctx, consumedCred.ID, consumedCred.EventID, scannerUserID, deviceID, gateID, auditResult)
	return outcome, nil
}

func (s *scanService) evaluate(
	ctx context.Context,
	token, eventID, scannerUserID, deviceID string,
	gateID *string,
	consume bool,
) (*ScanOutcome, error) {
	traceID := trace.SpanContextFromContext(ctx).TraceID().String()
	claims, err := s.qrGen.Verify(token)
	if err != nil {
		outcome := &ScanOutcome{Result: ScanResultInvalidSignature}
		observeScanByMode(consume, outcome.Result)
		_ = s.recordScan(ctx, claims, scannerUserID, deviceID, gateID, token, repository.ScanResultInvalidToken)
		s.log.Info("attendance scan result",
			zap.String("result", string(outcome.Result)),
			zap.String("eventId", eventID),
			zap.String("scannerUserId", scannerUserID),
			zap.String("deviceId", deviceID),
			zap.String("traceId", traceID),
		)
		return outcome, nil
	}

	// The scanner is authorized for eventID only. A valid QR for another event
	// is answered generically: no identifiers from the token in the response or
	// logs, no scan row and no credential change.
	wrongEvent := func() (*ScanOutcome, error) {
		outcome := &ScanOutcome{Result: ScanResultWrongEvent}
		observeScanByMode(consume, outcome.Result)
		s.log.Info("attendance scan result",
			zap.String("result", string(outcome.Result)),
			zap.String("eventId", eventID),
			zap.String("scannerUserId", scannerUserID),
			zap.String("deviceId", deviceID),
			zap.String("traceId", traceID),
		)
		return outcome, nil
	}
	if eventID != "" && canonicalID(claims.EventID) != canonicalID(eventID) {
		return wrongEvent()
	}

	cred, err := s.credRepo.FindByID(ctx, claims.CredentialID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			outcome := &ScanOutcome{
				Result:       ScanResultNotFound,
				CredentialID: claims.CredentialID,
				EventID:      claims.EventID,
			}
			observeScanByMode(consume, outcome.Result)
			_ = s.recordScan(ctx, claims, scannerUserID, deviceID, gateID, token, repository.ScanResultInvalidToken)
			s.log.Info("attendance scan result",
				zap.String("result", string(outcome.Result)),
				zap.String("credentialId", outcome.CredentialID),
				zap.String("eventId", outcome.EventID),
				zap.String("scannerUserId", scannerUserID),
				zap.String("deviceId", deviceID),
				zap.String("traceId", traceID),
			)
			return outcome, nil
		}
		return nil, fmt.Errorf("scan: find credential: %w", err)
	}

	// The stored pass, not only the token, must belong to the expected event.
	if eventID != "" && canonicalID(cred.EventID) != canonicalID(eventID) {
		return wrongEvent()
	}

	if cred.TokenVersion != claims.TokenVersion {
		outcome := &ScanOutcome{
			Result:       ScanResultInvalidSignature,
			CredentialID: cred.ID,
			EventID:      cred.EventID,
			Status:       cred.Status,
		}
		observeScanByMode(consume, outcome.Result)
		_ = s.recordScan(ctx, claims, scannerUserID, deviceID, gateID, token, repository.ScanResultInvalidToken)
		s.log.Info("attendance scan result",
			zap.String("result", string(outcome.Result)),
			zap.String("credentialId", outcome.CredentialID),
			zap.String("eventId", outcome.EventID),
			zap.String("scannerUserId", scannerUserID),
			zap.String("deviceId", deviceID),
			zap.String("traceId", traceID),
		)
		return outcome, nil
	}

	switch cred.Status {
	case repository.CredentialStatusRevoked, repository.CredentialStatusExpired:
		outcome := &ScanOutcome{
			Result:       ScanResultRevoked,
			CredentialID: cred.ID,
			EventID:      cred.EventID,
			Status:       cred.Status,
		}
		observeScanByMode(consume, outcome.Result)
		_ = s.recordScan(ctx, claims, scannerUserID, deviceID, gateID, token, repository.ScanResultDenied)
		s.log.Info("attendance scan result",
			zap.String("result", string(outcome.Result)),
			zap.String("credentialId", outcome.CredentialID),
			zap.String("eventId", outcome.EventID),
			zap.String("scannerUserId", scannerUserID),
			zap.String("deviceId", deviceID),
			zap.String("traceId", traceID),
		)
		return outcome, nil
	case repository.CredentialStatusUsed:
		outcome := &ScanOutcome{
			Result:       ScanResultAlreadyUsed,
			CredentialID: cred.ID,
			EventID:      cred.EventID,
			Status:       cred.Status,
		}
		observeScanByMode(consume, outcome.Result)
		_ = s.recordScan(ctx, claims, scannerUserID, deviceID, gateID, token, repository.ScanResultAlreadyUsed)
		s.log.Info("attendance scan result",
			zap.String("result", string(outcome.Result)),
			zap.String("credentialId", outcome.CredentialID),
			zap.String("eventId", outcome.EventID),
			zap.String("scannerUserId", scannerUserID),
			zap.String("deviceId", deviceID),
			zap.String("traceId", traceID),
		)
		return outcome, nil
	}

	// validate mode: do not consume credential.
	if !consume {
		outcome := &ScanOutcome{
			Result:       ScanResultValid,
			CredentialID: cred.ID,
			EventID:      cred.EventID,
			Status:       cred.Status,
		}
		observeScanByMode(consume, outcome.Result)
		_ = s.recordScan(ctx, claims, scannerUserID, deviceID, gateID, token, repository.ScanResultValidated)
		s.log.Info("attendance scan result",
			zap.String("result", string(outcome.Result)),
			zap.String("credentialId", outcome.CredentialID),
			zap.String("eventId", outcome.EventID),
			zap.String("scannerUserId", scannerUserID),
			zap.String("deviceId", deviceID),
			zap.String("traceId", traceID),
		)
		return outcome, nil
	}

	consumedCred, consumed, err := s.credRepo.ConsumeIssued(ctx, cred.ID, time.Now().UTC(), scannerUserID, deviceID, "")
	if err != nil {
		return nil, fmt.Errorf("scan: consume credential: %w", err)
	}
	if consumed {
		outcome := &ScanOutcome{
			Result:       ScanResultValid,
			CredentialID: consumedCred.ID,
			EventID:      consumedCred.EventID,
			Status:       consumedCred.Status,
		}
		observeScanByMode(consume, outcome.Result)
		_ = s.recordScan(ctx, claims, scannerUserID, deviceID, gateID, token, repository.ScanResultAdmitted)
		s.log.Info("attendance scan result",
			zap.String("result", string(outcome.Result)),
			zap.String("credentialId", outcome.CredentialID),
			zap.String("eventId", outcome.EventID),
			zap.String("scannerUserId", scannerUserID),
			zap.String("deviceId", deviceID),
			zap.String("traceId", traceID),
		)
		return outcome, nil
	}

	result, auditResult := ScanResultAlreadyUsed, repository.ScanResultAlreadyUsed
	if consumedCred.Status == repository.CredentialStatusRevoked {
		result, auditResult = ScanResultRevoked, repository.ScanResultDenied
	}
	outcome := &ScanOutcome{
		Result:       result,
		CredentialID: consumedCred.ID,
		EventID:      consumedCred.EventID,
		Status:       consumedCred.Status,
	}
	observeScanByMode(consume, outcome.Result)
	_ = s.recordScan(ctx, claims, scannerUserID, deviceID, gateID, token, auditResult)
	s.log.Info("attendance scan result",
		zap.String("result", string(outcome.Result)),
		zap.String("credentialId", outcome.CredentialID),
		zap.String("eventId", outcome.EventID),
		zap.String("scannerUserId", scannerUserID),
		zap.String("deviceId", deviceID),
		zap.String("traceId", traceID),
	)
	return outcome, nil
}

func (s *scanService) recordScan(
	ctx context.Context,
	claims *qr.Claims,
	scannerUserID, deviceID string,
	gateID *string,
	rawToken string,
	result repository.ScanResult,
) error {
	_, span := s.tracer.Start(ctx, "attendance.scan.audit")
	defer span.End()
	hash := sha256.Sum256([]byte(rawToken))
	rawHash := hex.EncodeToString(hash[:])

	eventID := ""
	var credentialID *string
	if claims != nil {
		eventID = claims.EventID
		if claims.CredentialID != "" {
			id := claims.CredentialID
			credentialID = &id
		}
	}
	if eventID == "" {
		eventID = uuid.Nil.String()
	}

	scan := &repository.ScanEvent{
		ID:            uuid.New().String(),
		CredentialID:  credentialID,
		EventID:       eventID,
		ScannerUserID: scannerUserID,
		DeviceID:      deviceID,
		GateID:        gateID,
		Mode:          repository.ScanModeQR,
		Result:        result,
		RawTokenHash:  &rawHash,
		ScannedAt:     time.Now().UTC(),
	}
	span.SetAttributes(
		attribute.String("attendance.scan.result", string(result)),
		attribute.String("attendance.scan.event_id", scan.EventID),
		attribute.String("attendance.scan.scanner_user_id", scan.ScannerUserID),
		attribute.String("attendance.scan.device_id", scan.DeviceID),
	)
	return s.scanRepo.Create(ctx, scan)
}

func (s *scanService) recordManualScan(
	ctx context.Context,
	credentialID, eventID string,
	scannerUserID, deviceID string,
	gateID *string,
	result repository.ScanResult,
) error {
	_, span := s.tracer.Start(ctx, "attendance.scan.audit_manual")
	defer span.End()

	if eventID == "" {
		eventID = uuid.Nil.String()
	}
	var credentialIDPtr *string
	if credentialID != "" {
		credentialIDPtr = &credentialID
	}
	scan := &repository.ScanEvent{
		ID:            uuid.New().String(),
		CredentialID:  credentialIDPtr,
		EventID:       eventID,
		ScannerUserID: scannerUserID,
		DeviceID:      deviceID,
		GateID:        gateID,
		Mode:          repository.ScanModeManual,
		Result:        result,
		ScannedAt:     time.Now().UTC(),
	}
	span.SetAttributes(
		attribute.String("attendance.scan.result", string(result)),
		attribute.String("attendance.scan.event_id", scan.EventID),
		attribute.String("attendance.scan.scanner_user_id", scan.ScannerUserID),
		attribute.String("attendance.scan.device_id", scan.DeviceID),
	)
	return s.scanRepo.Create(ctx, scan)
}

func observeScanByMode(consume bool, result ScanResultClass) {
	if consume {
		observeScanCheckIn(result)
		return
	}
	observeScanValidation(result)
}
