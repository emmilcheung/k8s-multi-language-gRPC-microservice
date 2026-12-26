package service

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/acme/attendance-service/internal/repository"
)

// HeldPass is one pass the caller holds, with its place in the order it came from.
type HeldPass struct {
	Credential *repository.AdmissionCredential
	// Number is the pass's 1-based position among all passes of its order. It
	// does not change when another pass of the order is transferred away.
	Number int
	// SeatID is set for seated orders.
	SeatID *string
}

// HeldPasses is what a user holds for a ticket, or for one order of it.
type HeldPasses struct {
	Passes []HeldPass
	// IssuedCount is how many passes the covered orders have been issued,
	// whoever holds them now. An order owner compares it with the quantity
	// bought to tell passes still being issued from passes sent to others.
	IssuedCount int
	// NotHeld reports that the order has passes but the caller holds none. It is
	// a result, not an error, because routers may redact error messages. It is
	// given to a caller who sent a pass of the order away, with IssuedCount, and
	// without it for an order with a pass that has no recorded buyer.
	NotHeld bool
}

// ListAdmissionPasses returns every pass buyerUserID holds for the ticket,
// limited to orderID when given. An order that has no passes yet gives an empty
// list. So does an order whose passes are all held by others, unless the caller
// sent one or one has no recorded buyer (see NotHeld).
func (s *attendanceService) ListAdmissionPasses(
	ctx context.Context,
	ticketID string,
	orderID *string,
	buyerUserID string,
) (*HeldPasses, error) {
	if buyerUserID == "" {
		return nil, ErrForbidden
	}
	if uuid.Validate(ticketID) != nil || (orderID != nil && uuid.Validate(*orderID) != nil) {
		return nil, repository.ErrNotFound
	}
	creds, err := s.credRepo.ListForHolder(ctx, ticketID, orderID, buyerUserID)
	if err != nil {
		return nil, err
	}

	// Orders stay in the order they were first issued.
	var orderIDs []string
	byOrder := map[string][]*repository.AdmissionCredential{}
	for _, cred := range creds {
		if _, seen := byOrder[cred.OrderID]; !seen {
			orderIDs = append(orderIDs, cred.OrderID)
		}
		byOrder[cred.OrderID] = append(byOrder[cred.OrderID], cred)
	}

	held := &HeldPasses{Passes: []HeldPass{}, IssuedCount: len(creds)}
	for _, id := range orderIDs {
		siblings := byOrder[id]
		slices.SortStableFunc(siblings, func(a, b *repository.AdmissionCredential) int {
			return unitIndex(a.IssuanceKey) - unitIndex(b.IssuanceKey)
		})
		for i, cred := range siblings {
			if cred.BuyerUserID == nil || *cred.BuyerUserID != buyerUserID {
				continue
			}
			pass := HeldPass{Credential: cred, Number: i + 1}
			if _, seatID, ok := strings.Cut(cred.IssuanceKey, ":seat:"); ok {
				pass.SeatID = &seatID
			}
			held.Passes = append(held.Passes, pass)
		}
	}
	if orderID != nil && len(creds) > 0 && len(held.Passes) == 0 {
		// The buyer who sent every pass issued so far still needs to know that
		// more are coming.
		ids := make([]string, len(creds))
		for i, cred := range creds {
			ids[i] = cred.ID
		}
		sent, err := s.credRepo.HasSentPass(ctx, buyerUserID, ids)
		if err != nil {
			return nil, err
		}
		switch {
		case sent:
			return &HeldPasses{Passes: []HeldPass{}, NotHeld: true, IssuedCount: len(creds)}, nil
		case slices.ContainsFunc(creds, hasNoBuyer):
			// Known limit: a pass with no recorded buyer leaves no way to tell
			// the order's buyer from a stranger, and the buyer must not be told
			// the passes are still being prepared.
			return &HeldPasses{Passes: []HeldPass{}, NotHeld: true}, nil
		default:
			// The same answer as for an order with no passes.
			return &HeldPasses{Passes: []HeldPass{}}, nil
		}
	}
	return held, nil
}

func hasNoBuyer(cred *repository.AdmissionCredential) bool {
	return cred.BuyerUserID == nil
}

// unitIndex is the position encoded in a general-admission issuance key. Other
// keys give 0 and so keep the order they were issued in.
func unitIndex(issuanceKey string) int {
	_, index, ok := strings.Cut(issuanceKey, ":unit:")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(index)
	if err != nil {
		return 0
	}
	return n
}
