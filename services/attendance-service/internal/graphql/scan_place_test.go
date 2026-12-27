package graph

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/acme/attendance-service/internal/repository"
	"github.com/acme/attendance-service/internal/service"
)

type scanCredential struct{ service.AttendanceService }

func (scanCredential) GetAdmissionPassByCredentialID(context.Context, string) (*repository.AdmissionCredential, error) {
	return &repository.AdmissionCredential{EventID: "show", IssuanceKey: "order:seat:11111111-1111-1111-1111-111111111111"}, nil
}

func TestScanPlaceOnlyForStationEvent(t *testing.T) {
	r := Resolver{Svc: scanCredential{}}
	outcome := &service.ScanOutcome{Result: service.ScanResultValid, CredentialID: "pass"}
	result, err := r.scanWithPlace(t.Context(), "show", outcome)
	require.NoError(t, err)
	require.NotNil(t, result.SeatID)
	require.Equal(t, "11111111-1111-1111-1111-111111111111", *result.SeatID)
	other, err := r.scanWithPlace(t.Context(), "other", outcome)
	require.NoError(t, err)
	require.Nil(t, other.SeatID)
	outcome.Result = service.ScanResultRevoked
	revoked, err := r.scanWithPlace(t.Context(), "show", outcome)
	require.NoError(t, err)
	require.Nil(t, revoked.SeatID)
}
