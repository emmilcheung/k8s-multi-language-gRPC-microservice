package postgres

import (
	"context"
	"fmt"
)

// usedPass is the one definition of a pass that was used to enter, for both the
// refund lookup and the refund notice. used_at stays set if the pass is revoked
// afterwards, so entry is not forgotten.
const usedPass = "(used_at IS NOT NULL OR status = 'USED')"

// OrderHasUsedPass reports whether any pass issued for the order has been used
// to enter, whoever holds that pass now. An order without passes has none used.
func (r *CredentialRepo) OrderHasUsedPass(ctx context.Context, orderID string) (bool, error) {
	const q = `
		SELECT EXISTS (
			SELECT 1 FROM admission_credentials
			WHERE order_id = $1 AND ` + usedPass + `)`

	var used bool
	if err := r.db.QueryRow(ctx, q, orderID).Scan(&used); err != nil {
		return false, fmt.Errorf("query used passes: %w", err)
	}
	return used, nil
}
