package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/acme/venue-service/internal/repository"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var _ repository.ZoneRepository = (*SectionRepo)(nil)

// sectionColumns reads a section with its price; use with sectionFrom.
const (
	sectionColumns = `s.id, s.plan_id, s.name, s.type, s.row_count, s.column_count,
		COALESCE(s.price_tier_id::text, ''), t.price::text, s.display_order, s.created_at, s.updated_at`
	sectionFrom = `FROM sections s LEFT JOIN price_tiers t ON t.id = s.price_tier_id`
)

func scanSection(row pgx.Row) (*repository.Section, error) {
	s := &repository.Section{}
	err := row.Scan(&s.ID, &s.PlanID, &s.Name, &s.Type, &s.RowCount, &s.ColumnCount,
		&s.PriceTierID, &s.Price, &s.DisplayOrder, &s.CreatedAt, &s.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, repository.ErrSectionNotFound
	}
	if err != nil {
		return nil, err
	}
	return s, nil
}

// listSections returns a plan's sections in the organizer's order. Sections
// that share a display_order stay in the order they were created.
func listSections(ctx context.Context, db querier, planID string) ([]*repository.Section, error) {
	rows, err := db.Query(ctx, `SELECT `+sectionColumns+` `+sectionFrom+`
		WHERE s.plan_id = $1
		ORDER BY s.display_order, s.created_at, s.id`, planID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sections []*repository.Section
	for rows.Next() {
		s, err := scanSection(rows)
		if err != nil {
			return nil, err
		}
		sections = append(sections, s)
	}
	return sections, rows.Err()
}

// inTx runs fn in the transaction carried by ctx (an audited change), or in a
// new one that commits when fn succeeds.
func inTx(ctx context.Context, pool *pgxpool.Pool, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if tx, ok := ctx.Value(txKey{}).(pgx.Tx); ok {
		return fn(ctx, tx)
	}
	return NewTxRunner(pool).InTx(ctx, fn)
}

type lockedPlan struct {
	status         repository.PlanStatus
	pricingMode    string
	assignmentMode string
}

// lockPlan makes zone changes and activation of one plan take turns. NO KEY
// UPDATE still lets a reservation insert its foreign key to the plan, which
// would otherwise deadlock with the seat locks taken here.
func lockPlan(ctx context.Context, tx pgx.Tx, planID string) (lockedPlan, error) {
	var p lockedPlan
	err := tx.QueryRow(ctx,
		`SELECT status, pricing_mode, assignment_mode FROM seating_plans WHERE id = $1 FOR NO KEY UPDATE`, planID,
	).Scan(&p.status, &p.pricingMode, &p.assignmentMode)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, repository.ErrPlanNotFound
	}
	return p, err
}

// findZone returns the section only if it belongs to the plan.
func findZone(ctx context.Context, tx querier, planID, sectionID string) (*repository.Section, error) {
	// Comparing as text makes a malformed id "not found" instead of a query error.
	return scanSection(tx.QueryRow(ctx, `SELECT `+sectionColumns+` `+sectionFrom+`
		WHERE s.plan_id = $1 AND s.id::text = lower($2)`, planID, sectionID))
}

// refuseIfInUse locks the zone's seats and fails when any of them is held,
// reserved or sold, even on legacy drafts.
func refuseIfInUse(ctx context.Context, tx pgx.Tx, sectionID string) error {
	if _, err := tx.Exec(ctx, `SELECT id FROM seats WHERE section_id = $1 ORDER BY id FOR UPDATE`, sectionID); err != nil {
		return err
	}
	// A separate statement, so it sees what committed while the locks were waited for.
	const q = `
		SELECT EXISTS (
			SELECT 1 FROM seats
			WHERE section_id = $1
			  AND (status IN ('RESERVED', 'SOLD') OR (status = 'HELD' AND (held_until IS NULL OR held_until > now())))
		)`
	var used bool
	if err := tx.QueryRow(ctx, q, sectionID).Scan(&used); err != nil {
		return err
	}
	if used {
		return repository.ErrZoneInUse
	}
	return nil
}

// refuseIfRecorded fails when the zone's seats must not be removed: a reservation record of any status still points at the zone.
// Call it after refuseIfInUse, which holds the seat locks.
func refuseIfRecorded(ctx context.Context, tx pgx.Tx, planID, sectionID string) error {
	const q = `
		SELECT EXISTS (
			SELECT 1 FROM seat_reservations WHERE plan_id = $1 AND section_id = $2
		) OR EXISTS (
			SELECT 1 FROM seats s JOIN seat_reservation_items i ON i.seat_id = s.id WHERE s.section_id = $2
		)`
	var recorded bool
	if err := tx.QueryRow(ctx, q, planID, sectionID).Scan(&recorded); err != nil {
		return err
	}
	if recorded {
		return repository.ErrZoneHasRecords
	}
	return nil
}

// pointZoneAt sets the price tier of the zone and of all its seats. Seats carry
// their own tier and it wins over the section's when a price is resolved.
func pointZoneAt(ctx context.Context, tx pgx.Tx, sectionID, tierID string) error {
	if _, err := tx.Exec(ctx,
		`UPDATE sections SET price_tier_id = NULLIF($2, '')::uuid, updated_at = now() WHERE id = $1`,
		sectionID, tierID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx,
		`UPDATE seats SET price_tier_id = NULLIF($2, '')::uuid, updated_at = now() WHERE section_id = $1`,
		sectionID, tierID)
	return err
}

// dropUnusedZoneTiers removes tiers made for this zone that nothing refers to.
func dropUnusedZoneTiers(ctx context.Context, tx pgx.Tx, sectionID string) error {
	_, err := tx.Exec(ctx, `
		DELETE FROM price_tiers t
		WHERE t.section_id = $1
		  AND NOT EXISTS (SELECT 1 FROM sections s WHERE s.price_tier_id = t.id)
		  AND NOT EXISTS (SELECT 1 FROM seats s WHERE s.price_tier_id = t.id)`, sectionID)
	return err
}

func insertZoneTier(ctx context.Context, tx pgx.Tx, z *repository.Section, price string) (string, error) {
	var id string
	err := tx.QueryRow(ctx,
		`INSERT INTO price_tiers (plan_id, name, price, section_id) VALUES ($1, $2, $3::numeric, $4) RETURNING id`,
		z.PlanID, z.Name, price, z.ID).Scan(&id)
	return id, err
}

// setZonePrice gives the zone its own price. A tier is rewritten only when it
// was made for this zone and nothing else uses it, so no other zone's price
// moves. Sending the price the zone already has keeps its current tier.
func setZonePrice(ctx context.Context, tx pgx.Tx, z *repository.Section, price *string) error {
	if price == nil {
		if err := pointZoneAt(ctx, tx, z.ID, ""); err != nil {
			return err
		}
		return dropUnusedZoneTiers(ctx, tx, z.ID)
	}

	tierID := z.PriceTierID
	if tierID != "" {
		var same, own bool
		const q = `
			SELECT t.price = $2::numeric,
			       COALESCE(t.section_id = $3, false)
			       AND NOT EXISTS (SELECT 1 FROM sections s WHERE s.price_tier_id = t.id AND s.id <> $3)
			       AND NOT EXISTS (SELECT 1 FROM seats s WHERE s.price_tier_id = t.id AND s.section_id <> $3)
			FROM price_tiers t WHERE t.id = $1`
		if err := tx.QueryRow(ctx, q, tierID, *price, z.ID).Scan(&same, &own); err != nil {
			return err
		}
		switch {
		case same:
			return pointZoneAt(ctx, tx, z.ID, tierID)
		case own:
			if _, err := tx.Exec(ctx, `UPDATE price_tiers SET price = $2::numeric WHERE id = $1`, tierID, *price); err != nil {
				return err
			}
			return pointZoneAt(ctx, tx, z.ID, tierID)
		}
	}

	tierID, err := insertZoneTier(ctx, tx, z, *price)
	if err != nil {
		return err
	}
	if err := pointZoneAt(ctx, tx, z.ID, tierID); err != nil {
		return err
	}
	return dropUnusedZoneTiers(ctx, tx, z.ID)
}

// lastDisplayOrder is the order that places a new zone after the others.
func lastDisplayOrder(ctx context.Context, tx pgx.Tx, planID string) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(display_order), 0) FROM sections WHERE plan_id = $1`, planID).Scan(&n)
	return n, err
}

// CreateZone adds a zone and its seats to a plan.
func (r *SectionRepo) CreateZone(ctx context.Context, z repository.NewZone) (*repository.Section, error) {
	var created *repository.Section
	err := inTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		s := z.Section
		p, err := lockPlan(ctx, tx, s.PlanID)
		if err != nil {
			return err
		}
		if err := p.allowGrowth(&s, z.Price != nil || s.PriceTierID != ""); err != nil {
			return err
		}
		if s.PriceTierID != "" {
			// Comparing as text makes a malformed id "not in the plan" instead of a query error.
			err := tx.QueryRow(ctx,
				`SELECT id FROM price_tiers WHERE plan_id = $1 AND id::text = lower($2)`,
				s.PlanID, s.PriceTierID).Scan(&s.PriceTierID)
			if errors.Is(err, pgx.ErrNoRows) {
				return repository.ErrPriceTierNotInPlan
			}
			if err != nil {
				return err
			}
		}
		if z.DisplayOrder != nil {
			s.DisplayOrder = *z.DisplayOrder
		} else {
			last, err := lastDisplayOrder(ctx, tx, s.PlanID)
			if err != nil {
				return err
			}
			s.DisplayOrder = last
		}
		if err := createSection(ctx, tx, &s); err != nil {
			return err
		}
		if z.Price != nil {
			tierID, err := insertZoneTier(ctx, tx, &s, *z.Price)
			if err != nil {
				return err
			}
			s.PriceTierID = tierID
			if _, err := tx.Exec(ctx, `UPDATE sections SET price_tier_id = $2 WHERE id = $1`, s.ID, tierID); err != nil {
				return err
			}
		}
		if err := bulkInsertSeats(ctx, tx, s.ID, s.PlanID, string(s.Type), s.PriceTierID, s.RowCount, s.ColumnCount); err != nil {
			return err
		}
		created, err = findZone(ctx, tx, s.PlanID, s.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// UpdateZone applies a partial change to a zone. Only drafts regenerate seats.
func (r *SectionRepo) UpdateZone(ctx context.Context, planID, sectionID string, c repository.ZoneChanges) (*repository.Section, *repository.Section, error) {
	var before, after *repository.Section
	err := inTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		p, err := lockPlan(ctx, tx, planID)
		if err != nil {
			return err
		}
		old, err := findZone(ctx, tx, planID, sectionID)
		if err != nil {
			return err
		}
		draft := p.status == repository.PlanStatusDraft
		if draft {
			if err := refuseIfInUse(ctx, tx, old.ID); err != nil {
				return err
			}
		}
		var skipped []repository.ZoneSeat
		next := *old
		if c.Name != nil {
			next.Name = *c.Name
		}
		if c.Type != nil {
			next.Type = *c.Type
		}
		if c.RowCount != nil {
			next.RowCount = *c.RowCount
		}
		if c.ColumnCount != nil {
			next.ColumnCount = *c.ColumnCount
		}
		if c.DisplayOrder != nil {
			next.DisplayOrder = *c.DisplayOrder
		}

		if !draft {
			if next.Type != old.Type {
				return repository.ErrModeLocked
			}
			if c.Price.Set {
				var same bool
				if err := tx.QueryRow(ctx, `SELECT $1::numeric IS NOT DISTINCT FROM $2::numeric`, old.Price, c.Price.Price).Scan(&same); err != nil {
					return err
				}
				if !same {
					return repository.ErrPlanNotDraft
				}
			}
			if next.Name != old.Name || next.DisplayOrder != old.DisplayOrder {
				if err := allowMove(ctx, tx, old.ID); err != nil {
					return err
				}
			}
		}
		// A GA zone has no rows of its own, so a row count below 1 is refused
		// rather than dropped. Turning a seated zone into a GA one may send 0,
		// as creating a GA zone may.
		if next.Type == repository.SectionTypeGA && c.RowCount != nil && *c.RowCount < 1 &&
			(*c.RowCount < 0 || old.Type == repository.SectionTypeGA) {
			return repository.ErrZoneSize
		}
		// A GA zone has one row: only its headcount (columnCount) means anything.
		if next.Type == repository.SectionTypeGA {
			if old.Type != next.Type || old.ColumnCount != next.ColumnCount {
				next.RowCount = 1
			} else {
				next.RowCount = old.RowCount
			}
		}
		resize := next.Type != old.Type || next.RowCount != old.RowCount || next.ColumnCount != old.ColumnCount
		if resize && (next.ColumnCount < 1 || next.RowCount < 1) {
			return repository.ErrZoneSize
		}
		if resize && !draft {
			skipped, err = resizeLive(ctx, tx, p, old, &next)
			if err != nil {
				return err
			}
		}
		if resize && draft {
			if err := refuseIfRecorded(ctx, tx, planID, old.ID); err != nil {
				return err
			}
		}

		if _, err := tx.Exec(ctx, `
			UPDATE sections
			SET name = $2, type = $3, row_count = $4, column_count = $5, display_order = $6, updated_at = now()
			WHERE id = $1`,
			old.ID, next.Name, next.Type, next.RowCount, next.ColumnCount, next.DisplayOrder); err != nil {
			return err
		}
		if next.Name != old.Name {
			if _, err := tx.Exec(ctx, `UPDATE price_tiers SET name = $2 WHERE section_id = $1`, old.ID, next.Name); err != nil {
				return err
			}
		}
		if resize && draft {
			if _, err := tx.Exec(ctx, `DELETE FROM seats WHERE section_id = $1`, old.ID); err != nil {
				return err
			}
			if err := bulkInsertSeats(ctx, tx, old.ID, planID, string(next.Type), old.PriceTierID, next.RowCount, next.ColumnCount); err != nil {
				return err
			}
		}
		if draft && c.Price.Set {
			if err := setZonePrice(ctx, tx, &next, c.Price.Price); err != nil {
				return err
			}
		}
		before = old
		after, err = findZone(ctx, tx, planID, old.ID)
		if err == nil {
			after.Skipped = skipped
		}
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

// DuplicateZone copies a zone's settings and price into a new zone with its own
// seats. The source is only read, so it may be one that is in use.
func (r *SectionRepo) DuplicateZone(ctx context.Context, planID, sectionID, name string) (*repository.Section, error) {
	var created *repository.Section
	err := inTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		p, err := lockPlan(ctx, tx, planID)
		if err != nil {
			return err
		}
		src, err := findZone(ctx, tx, planID, sectionID)
		if err != nil {
			return err
		}
		if err := p.allowGrowth(src, src.PriceTierID != ""); err != nil {
			return err
		}
		s := *src
		s.ID, s.Name = "", name
		if name == "" {
			s.Name = src.Name + " (copy)"
		}
		if s.DisplayOrder, err = lastDisplayOrder(ctx, tx, planID); err != nil {
			return err
		}
		if err := createSection(ctx, tx, &s); err != nil {
			return err
		}

		// A price made for the source is copied; a price tier the organizer
		// created stays shared, as it was chosen to be.
		if src.PriceTierID != "" {
			var own bool
			if err := tx.QueryRow(ctx, `SELECT COALESCE(section_id = $2, false) FROM price_tiers WHERE id = $1`,
				src.PriceTierID, src.ID).Scan(&own); err != nil {
				return err
			}
			if own {
				if s.PriceTierID, err = insertZoneTier(ctx, tx, &s, *src.Price); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE sections SET price_tier_id = $2 WHERE id = $1`, s.ID, s.PriceTierID); err != nil {
					return err
				}
			}
		}
		if err := bulkInsertSeats(ctx, tx, s.ID, planID, string(s.Type), s.PriceTierID, s.RowCount, s.ColumnCount); err != nil {
			return err
		}
		created, err = findZone(ctx, tx, planID, s.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// DeleteZone removes a zone, its seats, its own price and its layout node.
func (r *SectionRepo) DeleteZone(ctx context.Context, planID, sectionID string) (*repository.Section, error) {
	var deleted *repository.Section
	err := inTx(ctx, r.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := lockPlan(ctx, tx, planID)
		if err != nil {
			return err
		}
		old, err := findZone(ctx, tx, planID, sectionID)
		if err != nil {
			return err
		}
		if err := refuseIfInUse(ctx, tx, old.ID); err != nil {
			return err
		}
		if err := refuseIfRecorded(ctx, tx, planID, old.ID); err != nil {
			return err
		}
		if err := setZonePrice(ctx, tx, old, nil); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM sections WHERE id = $1`, old.ID); err != nil {
			return err
		}
		if err := removeZoneNodes(ctx, tx, planID, old.ID); err != nil {
			return err
		}
		deleted = old
		return nil
	})
	if err != nil {
		return nil, err
	}
	return deleted, nil
}

// removeZoneNodes drops a zone's nodes from the saved layout. The caller holds
// the plan row lock.
func removeZoneNodes(ctx context.Context, tx pgx.Tx, planID, zoneID string) error {
	var layout json.RawMessage
	if err := tx.QueryRow(ctx, `SELECT layout_json FROM seating_plans WHERE id = $1`, planID).Scan(&layout); err != nil {
		return err
	}
	return pruneStoredLayout(ctx, tx, planID, layout, func(id string) bool { return id == zoneID })
}

// pruneStoredLayout removes the zone nodes that drop selects from the plan's
// layout. stored must be what PostgreSQL returned for that layout: re-encoding a
// request body could repair or lose content that PostgreSQL would refuse.
func pruneStoredLayout(ctx context.Context, tx pgx.Tx, planID string, stored json.RawMessage, drop func(zoneID string) bool) error {
	pruned, changed, err := pruneLayout(stored, drop)
	if err != nil || !changed {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE seating_plans SET layout_json = $2, updated_at = now() WHERE id = $1`, planID, pruned)
	return err
}
