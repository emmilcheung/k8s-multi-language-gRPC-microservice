package graph

import (
	"context"
	"testing"

	"github.com/acme/venue-service/internal/repository"
)

type legacySeatSection struct{ repository.SectionRepository }

func (legacySeatSection) ListSectionsByPlan(context.Context, string) ([]*repository.Section, error) {
	return []*repository.Section{{ID: "box"}}, nil
}

func (legacySeatSection) FindSeatsBySection(context.Context, string) ([]*repository.Seat, error) {
	return []*repository.Seat{{ID: "legacy", RowLabel: "AA", ColumnNumber: 12}}, nil
}

func TestLoadSectionsPreservesBlankSeatCoordinates(t *testing.T) {
	sections, err := loadSections(context.Background(), legacySeatSection{}, "plan")
	if err != nil {
		t.Fatal(err)
	}
	seat := sections[0].Seats[0]
	if seat.ID != "legacy" || seat.Label != "" || seat.RowLabel != "AA" || seat.ColumnNumber != 12 {
		t.Fatalf("unexpected seat: %+v", seat)
	}
}
