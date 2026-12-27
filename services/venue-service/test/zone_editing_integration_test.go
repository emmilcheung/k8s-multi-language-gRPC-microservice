package test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gqlhandler "github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/acme/venue-service/internal/authz"
	gqlgraph "github.com/acme/venue-service/internal/graphql"
	"github.com/acme/venue-service/internal/handler"
	"github.com/acme/venue-service/internal/migrations"
	"github.com/acme/venue-service/internal/repository"
	pgrepo "github.com/acme/venue-service/internal/repository/postgres"
	"github.com/acme/venue-service/internal/security"
	"github.com/acme/venue-service/internal/service"
	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"go.uber.org/zap"
)

// zoneFixture serves the real plan, section and GraphQL handlers on a real
// database, with auditing on so changes run inside the audit transaction.
type zoneFixture struct {
	t        *testing.T
	pool     *pgxpool.Pool
	echo     *echo.Echo
	gql      http.Handler
	plans    *pgrepo.PlanRepo
	sections *pgrepo.SectionRepo
	tiers    *pgrepo.PriceTierRepo
	owner    string
}

func newZoneFixture(t *testing.T, pool *pgxpool.Pool) *zoneFixture {
	log := zap.NewNop()
	f := &zoneFixture{
		t: t, pool: pool, owner: uuid.NewString(),
		plans: pgrepo.NewPlanRepo(pool), sections: pgrepo.NewSectionRepo(pool), tiers: pgrepo.NewPriceTierRepo(pool),
	}
	org := service.NewOrganizerAccess(allowEverything{}, authz.ModeLog, nil, pgrepo.NewTxRunner(pool), log)
	verifier := security.NewCallerVerifier("")
	access := handler.NewAccess(verifier, org)
	sig := security.NewUserIDSignatureValidator("")

	f.echo = echo.New()
	handler.NewPlanHandler(f.plans, f.sections, sig, log).WithAccess(access, pgrepo.NewVenueRepo(pool)).
		RegisterRoutes(f.echo.Group("/api/seating-plans"))
	handler.NewSectionHandler(f.plans, f.sections, f.tiers, sig, log).WithAccess(access).WithZones(f.sections).
		RegisterRoutes(f.echo.Group("/api/seating-plans/:planId"))

	srv := gqlhandler.New(gqlgraph.NewExecutableSchema(gqlgraph.Config{Resolvers: &gqlgraph.Resolver{
		PlanRepo: f.plans, SectionRepo: f.sections, Access: org, Verifier: verifier,
	}}))
	srv.AddTransport(transport.POST{})
	f.gql = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.ServeHTTP(w, r.WithContext(gqlgraph.WithHTTPRequest(r.Context(), r)))
	})
	return f
}

func (f *zoneFixture) serve(h http.Handler, user, method, path, body string) (int, map[string]any) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-User-Id", user)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out := map[string]any{}
	if rec.Body.Len() > 0 {
		require.NoError(f.t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	}
	return rec.Code, out
}

func (f *zoneFixture) do(method, path, body string) (int, map[string]any) {
	return f.serve(f.echo, f.owner, method, "/api/seating-plans/"+path, body)
}

func (f *zoneFixture) activateGraphQL(planID string) map[string]any {
	body := fmt.Sprintf(`{"query":"mutation { activateSeatingPlan(id: \"%s\") { id status } }"}`, planID)
	_, out := f.serve(f.gql, f.owner, http.MethodPost, "/graphql", body)
	return out
}

func (f *zoneFixture) plan(pricingMode string) string {
	v := &repository.Venue{OrganizerID: f.owner, Name: "Hall", Capacity: 100, Timezone: "UTC"}
	require.NoError(f.t, pgrepo.NewVenueRepo(f.pool).Create(context.Background(), v))
	p := &repository.SeatingPlan{VenueID: v.ID, TicketID: uuid.NewString(), OrganizerID: f.owner, Name: "Plan",
		MaxSeatsPerOrder: 4, PricingMode: pricingMode}
	require.NoError(f.t, f.plans.Create(context.Background(), p))
	return p.ID
}

// zone adds a zone through the API and returns its id.
func (f *zoneFixture) zone(planID, body string) string {
	code, out := f.do(http.MethodPost, planID+"/sections", body)
	require.Equal(f.t, http.StatusCreated, code, out)
	return out["id"].(string)
}

func (f *zoneFixture) count(q string, args ...any) int {
	var n int
	require.NoError(f.t, f.pool.QueryRow(context.Background(), q, args...).Scan(&n))
	return n
}

func (f *zoneFixture) seats(zoneID string) int {
	return f.count(`SELECT count(*) FROM seats WHERE section_id = $1`, zoneID)
}

// price is what a reservation would charge for the zone's seats ("" = the
// ticket's own price).
func (f *zoneFixture) price(zoneID string) string {
	var p string
	require.NoError(f.t, f.pool.QueryRow(context.Background(), `
		SELECT string_agg(DISTINCT COALESCE(a.price, b.price)::text, ',')
		FROM seats s JOIN sections sec ON sec.id = s.section_id
		LEFT JOIN price_tiers a ON a.id = s.price_tier_id
		LEFT JOIN price_tiers b ON b.id = sec.price_tier_id
		WHERE s.section_id = $1 HAVING count(a.price) + count(b.price) > 0
		UNION ALL SELECT '' LIMIT 1`, zoneID).Scan(&p))
	return p
}

func (f *zoneFixture) status(planID string) repository.PlanStatus {
	p, err := f.plans.FindByID(context.Background(), planID)
	require.NoError(f.t, err)
	return p.Status
}

const seated = `{"name":"%s","type":"seated","rowCount":%d,"columnCount":%d}`

func TestZoneEditing(t *testing.T) {
	pool := startBackfillPool(t)
	ctx := context.Background()

	t.Run("organizer range from row 2 through 4 follows physical order", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		plan := f.plan("single")
		zone := f.zone(plan, fmt.Sprintf(seated, "A", 12, 2))
		seats, err := f.sections.ZoneSeats(ctx, plan, zone)
		require.NoError(t, err)
		require.Len(t, seats, 24)
		for i, seat := range seats {
			require.Equal(t, fmt.Sprintf("R%d", i/2+1), seat.RowLabel)
			require.Equal(t, i%2+1, seat.ColumnNumber)
		}
		var ids []string
		for _, seat := range seats[2:8] {
			ids = append(ids, seat.ID)
		}
		result, err := f.sections.SetClosed(ctx, plan, zone, ids, false, true)
		require.NoError(t, err)
		require.Equal(t, 6, result.Changed)
		require.Equal(t, 6, f.count(`SELECT count(*) FROM seats WHERE section_id = $1
			AND row_label IN ('R2', 'R3', 'R4') AND status = 'BLOCKED'`, zone))
	})

	t.Run("seats follow every change of size and type", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		plan := f.plan("single")
		z := f.zone(plan, fmt.Sprintf(seated, "A", 3, 4))

		for _, step := range []struct {
			body  string
			seats int
		}{
			{`{"rowCount":1,"columnCount":2}`, 2},
			{`{"rowCount":5,"columnCount":6}`, 30},
			{`{"name":"Renamed"}`, 30},
			{`{"type":"ga","columnCount":7}`, 7},
			{`{"columnCount":9}`, 9},
			{`{"type":"seated","rowCount":2,"columnCount":2}`, 4},
		} {
			code, out := f.do(http.MethodPatch, plan+"/sections/"+z, step.body)
			require.Equal(t, http.StatusOK, code, "%s: %v", step.body, out)
			assert.Equal(t, step.seats, f.seats(z), step.body)
		}

		for _, body := range []string{`{"rowCount":0}`, `{"columnCount":-1}`, `{"type":"ga","columnCount":0}`,
			`{"name":""}`, `{"type":"sofa"}`, `{"price":"-1"}`, `{"price":"1.005"}`, `{"price":5}`, `{"rowCount":99999999999}`} {
			code, out := f.do(http.MethodPatch, plan+"/sections/"+z, body)
			assert.Contains(t, []int{http.StatusBadRequest, http.StatusUnprocessableEntity}, code, "%s: %v", body, out)
		}
		assert.Equal(t, 4, f.seats(z), "a refused change leaves the zone alone")
		assert.Equal(t, 6, f.count(`SELECT count(*) FROM audit_log WHERE resource = $1 AND action = 'seating_plan.section_update'`,
			"seating_plan:"+plan))
	})

	t.Run("unpriced, free and priced are different, and one zone's price is its own", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		plan := f.plan("section")
		tier := &repository.PriceTier{PlanID: plan, Name: "Shared", Price: "20.00"}
		require.NoError(t, f.tiers.Create(ctx, tier))
		shared := fmt.Sprintf(`{"name":"%%s","type":"seated","rowCount":1,"columnCount":2,"priceTierId":"%s"}`, tier.ID)
		a := f.zone(plan, fmt.Sprintf(shared, "A"))
		b := f.zone(plan, fmt.Sprintf(shared, "B"))
		patch := func(zone, body string) map[string]any {
			code, out := f.do(http.MethodPatch, plan+"/sections/"+zone, body)
			require.Equal(t, http.StatusOK, code, out)
			return out
		}

		assert.Equal(t, "20.00", patch(a, `{"price":"20"}`)["price"])
		assert.Equal(t, tier.ID, patch(a, `{"name":"A"}`)["priceTierId"], "the same price keeps the tier")

		assert.Equal(t, "35.50", patch(a, `{"price":"35.50"}`)["price"])
		assert.Equal(t, "35.50", f.price(a))
		assert.Equal(t, "20.00", f.price(b))

		assert.Equal(t, "0.00", patch(a, `{"price":"0"}`)["price"])
		assert.Equal(t, "0.00", f.price(a))

		out := patch(a, `{"price":null}`)
		assert.Contains(t, out, "price")
		assert.Nil(t, out["price"])
		assert.NotContains(t, out, "priceTierId")
		assert.Equal(t, "", f.price(a))
		assert.Equal(t, "20.00", f.price(b))

		tiers, err := f.tiers.ListByPlan(ctx, plan)
		require.NoError(t, err)
		require.Len(t, tiers, 1, "the zone's own tiers are gone, the organizer's one stays")
		assert.Equal(t, "20.00", tiers[0].Price)

		// A tier made for a zone and then picked for another is not rewritten.
		own := patch(a, `{"price":"5"}`)["priceTierId"].(string)
		c := f.zone(plan, fmt.Sprintf(`{"name":"C","type":"seated","rowCount":1,"columnCount":1,"priceTierId":"%s"}`, own))
		patch(a, `{"price":"6"}`)
		assert.Equal(t, "5.00", f.price(c))
		assert.Equal(t, "6.00", f.price(a))

		code, _ := f.do(http.MethodPost, plan+"/sections", `{"name":"D","type":"ga","columnCount":3,"price":"1","priceTierId":"`+tier.ID+`"}`)
		assert.Equal(t, http.StatusUnprocessableEntity, code)
	})

	t.Run("duplicate and delete", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		plan := f.plan("section")
		a := f.zone(plan, `{"name":"A","type":"seated","rowCount":2,"columnCount":3,"price":"10"}`)
		b := f.zone(plan, `{"name":"B","type":"seated","rowCount":1,"columnCount":1}`)

		code, out := f.do(http.MethodPost, plan+"/sections/"+a+"/duplicate", "")
		require.Equal(t, http.StatusCreated, code, out)
		copyID := out["id"].(string)
		assert.Equal(t, "A (copy)", out["name"])
		assert.Equal(t, "10.00", out["price"])
		assert.Equal(t, 6, f.seats(copyID))
		assert.Equal(t, 6, f.seats(a))

		code, _ = f.do(http.MethodPatch, plan+"/sections/"+copyID, `{"price":"99"}`)
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, "10.00", f.price(a))

		code, out = f.do(http.MethodPatch, plan+"/layout", fmt.Sprintf(
			`{"layoutJson":{"nodes":[{"id":"%s","position":{"x":1,"y":2},"size":{"width":30,"height":40},"data":{}},{"id":"%s","position":{"x":5,"y":6},"data":{}}],"viewport":{"zoom":2}}}`, a, b))
		require.Equal(t, http.StatusOK, code, out)
		assert.Equal(t, 6, f.seats(a), "layout size is not headcount")
		code, out = f.do(http.MethodGet, plan, "")
		require.Equal(t, http.StatusOK, code)
		nodes := out["layoutJson"].(map[string]any)["nodes"].([]any)
		assert.Equal(t, map[string]any{"width": 30.0, "height": 40.0}, nodes[0].(map[string]any)["size"])
		assert.NotContains(t, nodes[1].(map[string]any), "size")

		code, _ = f.do(http.MethodDelete, plan+"/sections/"+a, "")
		require.Equal(t, http.StatusNoContent, code)
		assert.Zero(t, f.seats(a))
		assert.Zero(t, f.count(`SELECT count(*) FROM price_tiers WHERE plan_id = $1 AND price = 10`, plan))
		code, out = f.do(http.MethodGet, plan, "")
		require.Equal(t, http.StatusOK, code)
		layout := out["layoutJson"].(map[string]any)
		require.Len(t, layout["nodes"].([]any), 1)
		assert.Equal(t, b, layout["nodes"].([]any)[0].(map[string]any)["id"])
		assert.Equal(t, map[string]any{"zoom": 2.0}, layout["viewport"])

		code, _ = f.do(http.MethodDelete, plan+"/sections/"+b, "")
		require.Equal(t, http.StatusNoContent, code)
		code, out = f.do(http.MethodGet, plan, "")
		require.Equal(t, http.StatusOK, code)
		assert.Empty(t, out["layoutJson"].(map[string]any)["nodes"])
		code, _ = f.do(http.MethodDelete, plan+"/sections/"+b, "")
		assert.Equal(t, http.StatusNotFound, code)
		assert.Equal(t, 2, f.count(`SELECT count(*) FROM audit_log WHERE resource = $1 AND action = 'seating_plan.section_delete'`,
			"seating_plan:"+plan))
	})

	t.Run("order is stable, editable and copied from the venue", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		plan := f.plan("single")
		p, err := f.plans.FindByID(ctx, plan)
		require.NoError(t, err)
		for _, v := range []struct {
			name  string
			order int
		}{{"third", 2}, {"first", 1}, {"second", 1}} {
			_, err := pool.Exec(ctx, `INSERT INTO venue_sections (venue_id, name, type, row_count, column_count, display_order)
				VALUES ($1, $2, 'seated', 1, 1, $3)`, p.VenueID, v.name, v.order)
			require.NoError(t, err)
		}
		_, err = f.sections.ProvisionFromVenue(ctx, plan, p.VenueID)
		require.NoError(t, err)
		names := func() (out []string) {
			zones, err := f.sections.ListSectionsByPlan(ctx, plan)
			require.NoError(t, err)
			for _, z := range zones {
				out = append(out, z.Name)
			}
			return out
		}
		assert.Equal(t, []string{"first", "second", "third"}, names())

		added := f.zone(plan, fmt.Sprintf(seated, "added", 1, 1))
		assert.Equal(t, []string{"first", "second", "third", "added"}, names())
		code, _ := f.do(http.MethodPatch, plan+"/sections/"+added, `{"displayOrder":0}`)
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, []string{"added", "first", "second", "third"}, names())
	})

	t.Run("only the owner, only through the zone's own plan, including after opening", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		plan, other := f.plan("single"), f.plan("single")
		z := f.zone(plan, fmt.Sprintf(seated, "A", 1, 2))
		calls := []struct{ method, suffix, body string }{
			{http.MethodPatch, "", `{"rowCount":3}`},
			{http.MethodDelete, "", ""},
			{http.MethodPost, "/duplicate", ""},
		}
		for _, c := range calls {
			code, _ := f.serve(f.echo, uuid.NewString(), c.method, "/api/seating-plans/"+plan+"/sections/"+z+c.suffix, c.body)
			assert.Equal(t, http.StatusForbidden, code, "another account: %s%s", c.method, c.suffix)
			code, _ = f.serve(f.echo, "", c.method, "/api/seating-plans/"+plan+"/sections/"+z+c.suffix, c.body)
			assert.Equal(t, http.StatusUnauthorized, code, "signed out: %s%s", c.method, c.suffix)
			code, _ = f.do(c.method, other+"/sections/"+z+c.suffix, c.body)
			assert.Equal(t, http.StatusNotFound, code, "another plan: %s%s", c.method, c.suffix)
			code, _ = f.do(c.method, plan+"/sections/not-an-id"+c.suffix, c.body)
			assert.Equal(t, http.StatusNotFound, code, "bad id: %s%s", c.method, c.suffix)
		}

		code, out := f.do(http.MethodPost, plan+"/activate", "")
		require.Equal(t, http.StatusOK, code, out)
		for _, status := range []repository.PlanStatus{repository.PlanStatusActive, repository.PlanStatusInactive} {
			require.Equal(t, status, f.status(plan))
			for _, c := range calls {
				code, _ := f.serve(f.echo, uuid.NewString(), c.method, "/api/seating-plans/"+plan+"/sections/"+z+c.suffix, c.body)
				assert.Equal(t, http.StatusForbidden, code)
			}
			added := f.zone(plan, fmt.Sprintf(seated, "B", 1, 1))
			code, out := f.do(http.MethodPatch, plan+"/sections/"+added, `{"rowCount":3}`)
			require.Equal(t, http.StatusOK, code, out)
			code, out = f.do(http.MethodPost, plan+"/sections/"+added+"/duplicate", `{"name":"Copy"}`)
			require.Equal(t, http.StatusCreated, code, out)
			assert.Equal(t, 3, f.seats(out["id"].(string)))
			code, out = f.do(http.MethodDelete, plan+"/sections/"+added, "")
			require.Equal(t, http.StatusNoContent, code, out)
			if status == repository.PlanStatusActive {
				code, _ := f.do(http.MethodPost, plan+"/deactivate", "")
				require.Equal(t, http.StatusOK, code)
			}
		}
		assert.Equal(t, 2, f.seats(z))
	})

	t.Run("a zone with holds or reservations stays untouched", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		reservations := pgrepo.NewReservationRepo(pool)
		cases := map[string]func(plan, zone string, seats []string){
			"held": func(plan, _ string, seats []string) {
				require.NoError(t, f.sections.HoldSeats(ctx, plan, seats, uuid.NewString(), time.Now().Add(time.Hour), 0))
			},
			"reserved": func(plan, zone string, seats []string) {
				res := &repository.SeatReservation{ID: uuid.NewString(), Status: repository.ReservationStatusReserved, PlanID: plan, TicketID: uuid.NewString(), UserID: uuid.NewString(), SectionID: zone}
				require.NoError(t, reservations.AtomicReserveAndCreate(ctx, seats, res, "10.00", 0))
			},
			"released reservation": func(plan, zone string, seats []string) {
				res := &repository.SeatReservation{ID: uuid.NewString(), Status: repository.ReservationStatusReserved, PlanID: plan, TicketID: uuid.NewString(), UserID: uuid.NewString(), SectionID: zone}
				require.NoError(t, reservations.AtomicReserveAndCreate(ctx, seats, res, "10.00", 0))
				_, err := pool.Exec(ctx, `UPDATE seat_reservations SET status = 'RELEASED' WHERE plan_id = $1`, plan)
				require.NoError(t, err)
				_, err = pool.Exec(ctx, `UPDATE seats SET status = 'AVAILABLE', held_by = NULL WHERE section_id = $1`, zone)
				require.NoError(t, err)
			},
		}
		for name, use := range cases {
			plan := f.plan("section")
			z := f.zone(plan, `{"name":"A","type":"seated","rowCount":1,"columnCount":2,"price":"10"}`)
			var seat string
			require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM seats WHERE section_id = $1 LIMIT 1`, z).Scan(&seat))
			use(plan, z, []string{seat})

			// Name, price and order change no seat, so only seats in use block them.
			labels := []string{`{"name":"B"}`, `{"price":"1"}`, `{"displayOrder":3}`}
			released := name == "released reservation"
			wantLabels := http.StatusConflict
			if released {
				wantLabels = http.StatusOK
			}
			for _, body := range labels {
				code, out := f.do(http.MethodPatch, plan+"/sections/"+z, body)
				assert.Equal(t, wantLabels, code, "%s %s: %v", name, body, out)
			}
			for _, body := range []string{`{"rowCount":3}`, `{"columnCount":1}`, `{"type":"ga","columnCount":2}`} {
				code, out := f.do(http.MethodPatch, plan+"/sections/"+z, body)
				assert.Equal(t, http.StatusConflict, code, "%s %s: %v", name, body, out)
			}
			code, out := f.do(http.MethodDelete, plan+"/sections/"+z, "")
			assert.Equal(t, http.StatusConflict, code, "%s delete: %v", name, out)
			assert.Equal(t, 2, f.seats(z), name)
			if released {
				assert.Equal(t, "1.00", f.price(z), name)
				assert.Equal(t, 1, f.count(`SELECT count(*) FROM seat_reservation_items WHERE section_id = $1 AND price = 10`, z),
					"the record keeps the price it was made at")
			} else {
				assert.Equal(t, "10.00", f.price(z), name)
			}
			code, _ = f.do(http.MethodPost, plan+"/sections/"+z+"/duplicate", "")
			assert.Equal(t, http.StatusCreated, code, "copying reads the zone only")
		}

		// A hold whose time has run out does not keep the zone locked.
		plan := f.plan("single")
		z := f.zone(plan, fmt.Sprintf(seated, "A", 1, 2))
		_, err := pool.Exec(ctx, `UPDATE seats SET status = 'HELD', held_by = $2, held_until = now() - interval '1 minute' WHERE section_id = $1`, z, uuid.NewString())
		require.NoError(t, err)
		code, out := f.do(http.MethodDelete, plan+"/sections/"+z, "")
		assert.Equal(t, http.StatusNoContent, code, out)
	})

	t.Run("REST and GraphQL activation give the same answer", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		// Each case builds its own plan; want is the refusal, "" means on sale.
		cases := []struct {
			name, mode string
			zones      []string
			status     int
			want       string
			unpriced   []string
		}{
			{"no zones", "single", nil, 422, "plan must have at least one section before activation", nil},
			{"no seats", "single", []string{`{"name":"A","type":"seated","rowCount":1,"columnCount":1}`}, 422, repository.ErrPlanHasNoSeats.Error(), nil},
			{"ga priced per zone", "section", []string{`{"name":"G","type":"ga","columnCount":5,"price":"1"}`}, 400, repository.ErrGAInZonePricing.Error(), nil},
			{"ga priced per seat", "seat", []string{`{"name":"G","type":"ga","columnCount":5}`}, 400, repository.ErrGAInZonePricing.Error(), nil},
			{"two unpriced zones", "section", []string{
				`{"name":"A","type":"seated","rowCount":1,"columnCount":1}`,
				`{"name":"Free","type":"seated","rowCount":1,"columnCount":1,"price":"0"}`,
				`{"name":"C","type":"seated","rowCount":1,"columnCount":1}`,
			}, 422, "every zone needs a price before activation: A, C", []string{"A", "C"}},
			{"every zone priced, one free", "section", []string{
				`{"name":"Free","type":"seated","rowCount":1,"columnCount":1,"price":"0"}`,
				`{"name":"A","type":"seated","rowCount":1,"columnCount":1,"price":"3"}`,
			}, 200, "", nil},
			{"single price needs no zone price", "single", []string{`{"name":"A","type":"seated","rowCount":1,"columnCount":1}`}, 200, "", nil},
			{"per seat needs no zone price", "seat", []string{`{"name":"A","type":"seated","rowCount":1,"columnCount":1}`}, 200, "", nil},
			{"ga without a row count", "single", []string{`{"name":"G","type":"ga","columnCount":5}`}, 200, "", nil},
		}
		for _, tc := range cases {
			build := func() string {
				plan := f.plan(tc.mode)
				for _, z := range tc.zones {
					f.zone(plan, z)
				}
				if tc.name == "no seats" { // only stored data can be this empty
					_, err := pool.Exec(ctx, `UPDATE sections SET row_count = 0, column_count = 0 WHERE plan_id = $1`, plan)
					require.NoError(t, err)
				}
				return plan
			}
			viaREST, viaGraphQL := build(), build()

			code, rest := f.do(http.MethodPost, viaREST+"/activate", "")
			gql := f.activateGraphQL(viaGraphQL)
			assert.Equal(t, tc.status, code, "%s: %v", tc.name, rest)
			assert.Equal(t, f.status(viaREST), f.status(viaGraphQL), tc.name)
			errs, _ := gql["errors"].([]any)
			if tc.want == "" {
				assert.Empty(t, errs, tc.name)
				assert.Equal(t, repository.PlanStatusActive, f.status(viaGraphQL), tc.name)
				continue
			}
			assert.Equal(t, tc.want, rest["error"], tc.name)
			require.Len(t, errs, 1, "%s: %v", tc.name, gql)
			first := errs[0].(map[string]any)
			assert.Equal(t, "unprocessable: "+tc.want, first["message"], tc.name)
			assert.Equal(t, repository.PlanStatusDraft, f.status(viaGraphQL), tc.name)
			if tc.unpriced != nil {
				names := func(list any) (out []string) {
					for _, z := range list.([]any) {
						assert.NotEmpty(t, z.(map[string]any)["id"])
						out = append(out, z.(map[string]any)["name"].(string))
					}
					return out
				}
				assert.Equal(t, tc.unpriced, names(rest["unpricedSections"]))
				assert.Equal(t, tc.unpriced, names(first["extensions"].(map[string]any)["unpricedSections"]))
			}
		}
	})

	t.Run("a paused plan resumes with an unpriced zone, a draft does not", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		resume := map[string]func(plan string){
			"REST": func(plan string) {
				code, out := f.do(http.MethodPost, plan+"/activate", "")
				require.Equal(t, http.StatusOK, code, out)
			},
			"GraphQL": func(plan string) {
				out := f.activateGraphQL(plan)
				require.Nil(t, out["errors"], out)
			},
		}
		for name, activate := range resume {
			plan := f.plan("section")
			f.zone(plan, `{"name":"Priced","type":"seated","rowCount":1,"columnCount":1,"price":"5"}`)
			unpriced := f.zone(plan, `{"name":"Unpriced","type":"seated","rowCount":1,"columnCount":1}`)
			const refusal = "every zone needs a price before activation: Unpriced"

			code, out := f.do(http.MethodPost, plan+"/activate", "")
			assert.Equal(t, http.StatusUnprocessableEntity, code, out)
			assert.Equal(t, refusal, out["error"])
			assert.Contains(t, fmt.Sprint(f.activateGraphQL(plan)["errors"]), "unprocessable: "+refusal)
			require.Equal(t, repository.PlanStatusDraft, f.status(plan))

			// Earlier releases put such a plan on sale without asking for prices.
			_, err := pool.Exec(ctx, `UPDATE seating_plans SET status = 'active' WHERE id = $1`, plan)
			require.NoError(t, err)
			pause := func() {
				code, out := f.do(http.MethodPost, plan+"/deactivate", "")
				require.Equal(t, http.StatusOK, code, out)
				require.Equal(t, repository.PlanStatusInactive, f.status(plan))
			}
			pause()
			activate(plan)
			assert.Equal(t, repository.PlanStatusActive, f.status(plan), name)

			// Every other rule still applies to a paused plan.
			pause()
			_, err = pool.Exec(ctx, `UPDATE sections SET column_count = 0 WHERE plan_id = $1`, plan)
			require.NoError(t, err)
			code, out = f.do(http.MethodPost, plan+"/activate", "")
			assert.Equal(t, http.StatusUnprocessableEntity, code, out)
			assert.Equal(t, repository.ErrPlanHasNoSeats.Error(), out["error"])
			assert.Contains(t, fmt.Sprint(f.activateGraphQL(plan)["errors"]), "unprocessable: "+repository.ErrPlanHasNoSeats.Error())
			assert.Equal(t, repository.PlanStatusInactive, f.status(plan))

			code, out = f.do(http.MethodPatch, plan+"/sections/"+unpriced, `{"price":"1"}`)
			assert.Equal(t, http.StatusConflict, code, out)
		}
	})

	t.Run("a change and an activation take turns", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		newPlan := func() (string, string) {
			plan := f.plan("section")
			return plan, f.zone(plan, `{"name":"A","type":"seated","rowCount":1,"columnCount":2,"price":"10"}`)
		}
		unprice := repository.ZoneChanges{Price: repository.PriceChange{Set: true}}
		// hold runs first in a transaction that stays open while second starts.
		hold := func(first, second func(ctx context.Context) error) error {
			done := make(chan error, 1)
			require.NoError(t, pgrepo.NewTxRunner(pool).InTx(ctx, func(txCtx context.Context, _ pgx.Tx) error {
				require.NoError(t, first(txCtx))
				go func() { done <- second(ctx) }()
				select {
				case err := <-done:
					t.Errorf("did not wait for the open change, returned %v", err)
					done <- err
				case <-time.After(500 * time.Millisecond):
				}
				return nil
			}))
			return <-done
		}

		plan, z := newPlan()
		err := hold(
			func(ctx context.Context) error { _, _, err := f.sections.UpdateZone(ctx, plan, z, unprice); return err },
			func(ctx context.Context) error { return f.plans.Activate(ctx, plan, 1) })
		var unpriced *repository.UnpricedZonesError
		assert.ErrorAs(t, err, &unpriced)
		assert.Equal(t, repository.PlanStatusDraft, f.status(plan))

		plan, z = newPlan()
		err = hold(
			func(ctx context.Context) error { return f.plans.Activate(ctx, plan, 1) },
			func(ctx context.Context) error { _, _, err := f.sections.UpdateZone(ctx, plan, z, unprice); return err })
		assert.ErrorIs(t, err, repository.ErrPlanNotDraft)
		assert.Equal(t, "10.00", f.price(z))
	})

	t.Run("a reservation that waited for a price edit pays the new price", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		reservations := pgrepo.NewReservationRepo(pool)
		set := func(price string) repository.PriceChange { return repository.PriceChange{Set: true, Price: &price} }
		for name, tc := range map[string]struct {
			create, edit, want string
			auto               bool
		}{
			"rewritten tier":                 {`,"price":"30"`, "5", "5.00", false},
			"new tier":                       {``, "7", "7.00", false},
			"automatic, with rewritten tier": {`,"price":"30"`, "5", "5.00", true},
			"automatic, with new tier":       {``, "7", "7.00", true},
		} {
			plan := f.plan("single")
			z := f.zone(plan, `{"name":"A","type":"seated","rowCount":1,"columnCount":1`+tc.create+`}`)
			var seat string
			require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM seats WHERE section_id = $1`, z).Scan(&seat))
			res := &repository.SeatReservation{ID: uuid.NewString(), Status: repository.ReservationStatusReserved,
				PlanID: plan, TicketID: uuid.NewString(), UserID: uuid.NewString(), SectionID: z}
			done := make(chan error, 1)
			require.NoError(t, pgrepo.NewTxRunner(pool).InTx(ctx, func(txCtx context.Context, _ pgx.Tx) error {
				_, _, err := f.sections.UpdateZone(txCtx, plan, z, repository.ZoneChanges{Price: set(tc.edit)})
				require.NoError(t, err)
				go func() {
					if tc.auto {
						done <- reservations.AutoAssignAndCreate(ctx, res, "10.00", 0,
							func([]*repository.Seat) ([]string, error) { return []string{seat}, nil })
						return
					}
					done <- reservations.AtomicReserveAndCreate(ctx, []string{seat}, res, "10.00", 0)
				}()
				require.Eventually(t, func() bool {
					return f.count(`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock'`) > 0
				}, 5*time.Second, 20*time.Millisecond, "the reservation waits for the edit")
				return nil
			}))
			require.NoError(t, <-done, name)
			var charged string
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT price::text FROM seat_reservation_items WHERE reservation_id = $1`, res.ID).Scan(&charged))
			assert.Equal(t, tc.want, charged, name)
		}
	})

	t.Run("a paused plan with a ga zone and zone pricing resumes", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		for _, mode := range []string{"section", "seat"} {
			for _, api := range []string{"REST", "GraphQL"} {
				plan := f.plan(mode)
				f.zone(plan, `{"name":"G","type":"ga","rowCount":0,"columnCount":5}`)
				_, err := pool.Exec(ctx, `UPDATE seating_plans SET status = 'inactive' WHERE id = $1`, plan)
				require.NoError(t, err)
				if api == "REST" {
					code, out := f.do(http.MethodPost, plan+"/activate", "")
					assert.Equal(t, http.StatusOK, code, "%s: %v", mode, out)
				} else {
					out := f.activateGraphQL(plan)
					assert.Nil(t, out["errors"], "%s: %v", mode, out)
				}
				assert.Equal(t, repository.PlanStatusActive, f.status(plan), "%s %s", mode, api)
			}
		}
	})

	t.Run("a zone that cannot be created leaves nothing behind", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		plan, other := f.plan("single"), f.plan("single")
		foreign := &repository.PriceTier{PlanID: other, Name: "Theirs", Price: "1.00"}
		require.NoError(t, f.tiers.Create(ctx, foreign))
		for _, fields := range []string{
			`"type":"seated","rowCount":0,"columnCount":2`,
			`"type":"seated","rowCount":2,"columnCount":0`,
			`"type":"seated"`,
			`"type":"ga","columnCount":0`,
			`"type":"ga","rowCount":-1,"columnCount":2`,
			`"type":"seated","rowCount":1,"columnCount":1,"priceTierId":"` + uuid.NewString() + `"`,
			`"type":"seated","rowCount":1,"columnCount":1,"priceTierId":"` + foreign.ID + `"`,
			`"type":"seated","rowCount":1,"columnCount":1,"priceTierId":"not-an-id"`,
		} {
			code, out := f.do(http.MethodPost, plan+"/sections", `{"name":"A",`+fields+`}`)
			assert.Equal(t, http.StatusUnprocessableEntity, code, "%s: %v", fields, out)
		}
		assert.Zero(t, f.count(`SELECT count(*) FROM sections WHERE plan_id = $1`, plan))
		assert.Zero(t, f.count(`SELECT count(*) FROM seats WHERE plan_id = $1`, plan))
		assert.Zero(t, f.count(`SELECT count(*) FROM audit_log WHERE resource = $1`, "seating_plan:"+plan))
	})

	t.Run("a ga zone refuses a row count below one", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		plan := f.plan("single")
		ga := f.zone(plan, `{"name":"G","type":"ga","rowCount":0,"columnCount":5}`)
		for _, body := range []string{`{"rowCount":-7}`, `{"rowCount":0}`, `{"name":"B","rowCount":0,"columnCount":6}`} {
			code, out := f.do(http.MethodPatch, plan+"/sections/"+ga, body)
			assert.Equal(t, http.StatusUnprocessableEntity, code, "%s: %v", body, out)
		}
		assert.Equal(t, 1, f.count(`SELECT count(*) FROM sections WHERE id = $1 AND name = 'G' AND column_count = 5`, ga))

		z := f.zone(plan, fmt.Sprintf(seated, "S", 2, 2))
		code, out := f.do(http.MethodPatch, plan+"/sections/"+z, `{"type":"ga","rowCount":-1,"columnCount":3}`)
		assert.Equal(t, http.StatusUnprocessableEntity, code, out)
		// The draft editor sends this when it turns a seated zone into a ga one.
		code, out = f.do(http.MethodPatch, plan+"/sections/"+z, `{"type":"ga","rowCount":0,"columnCount":3}`)
		assert.Equal(t, http.StatusOK, code, out)
		assert.Equal(t, 3, f.seats(z))
	})

	t.Run("a saved layout does not bring back a deleted zone", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		plan := f.plan("single")
		keep := f.zone(plan, fmt.Sprintf(seated, "A", 1, 1))
		layout := func(gone string) string {
			return fmt.Sprintf(`{"layoutJson":{"nodes":[{"id":"stage"},{"id":"%s","position":{"x":1,"y":1},"data":{}},{"id":"%s","position":{"x":2,"y":2},"data":{}},{"data":{}}],"viewport":{"zoom":2}}}`,
				gone, strings.ToUpper(keep))
		}
		ids := func() (out []any) {
			code, body := f.do(http.MethodGet, plan, "")
			require.Equal(t, http.StatusOK, code)
			stored := body["layoutJson"].(map[string]any)
			assert.Equal(t, map[string]any{"zoom": 2.0}, stored["viewport"])
			for _, n := range stored["nodes"].([]any) {
				out = append(out, n.(map[string]any)["id"])
			}
			return out
		}
		want := []any{"stage", strings.ToUpper(keep), nil}

		gone := f.zone(plan, fmt.Sprintf(seated, "B", 1, 1))
		code, out := f.do(http.MethodPatch, plan+"/layout", layout(gone))
		require.Equal(t, http.StatusOK, code, out)
		code, _ = f.do(http.MethodDelete, plan+"/sections/"+gone, "")
		require.Equal(t, http.StatusNoContent, code)
		code, out = f.do(http.MethodPatch, plan+"/layout", layout(gone))
		require.Equal(t, http.StatusOK, code, out)
		assert.Equal(t, want, ids(), "saved after the delete")

		gone = f.zone(plan, fmt.Sprintf(seated, "C", 1, 1))
		var body struct {
			LayoutJSON json.RawMessage `json:"layoutJson"`
		}
		require.NoError(t, json.Unmarshal([]byte(layout(gone)), &body))
		done := make(chan error, 1)
		require.NoError(t, pgrepo.NewTxRunner(pool).InTx(ctx, func(txCtx context.Context, _ pgx.Tx) error {
			_, err := f.sections.DeleteZone(txCtx, plan, gone)
			require.NoError(t, err)
			go func() { done <- f.plans.SaveLayout(ctx, plan, f.owner, body.LayoutJSON) }()
			require.Eventually(t, func() bool {
				return f.count(`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock'`) > 0
			}, 5*time.Second, 20*time.Millisecond, "the save waits for the delete")
			return nil
		}))
		require.NoError(t, <-done)
		assert.Equal(t, want, ids(), "saved while deleting")

		// Layouts without a node list are stored as sent.
		code, out = f.do(http.MethodPatch, plan+"/layout", `{"layoutJson":{"rows":1}}`)
		require.Equal(t, http.StatusOK, code, out)
		assert.Equal(t, map[string]any{"rows": 1.0}, out["layoutJson"])
	})

	t.Run("only a node in the form of a zone node is dropped from a layout", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		plan := f.plan("single")
		stored := func() any {
			var raw []byte
			require.NoError(t, pool.QueryRow(ctx, `SELECT layout_json->'nodes' FROM seating_plans WHERE id = $1`, plan).Scan(&raw))
			var nodes any
			require.NoError(t, json.Unmarshal(raw, &nodes))
			return nodes
		}
		for _, deleteFirst := range []bool{false, true} {
			gone := f.zone(plan, fmt.Sprintf(seated, "A", 1, 1))
			const at = `"position":{"x":1,"y":2}`
			// Each id is shaped like a zone's; none of these nodes is a zone node.
			var others []string
			for _, id := range []string{uuid.NewString(), gone, strings.ToUpper(gone)} {
				for _, rest := range []string{
					`"type":"stage",` + at + `,"data":{}`,
					at + `,"data":{"kind":"stage"}`,
					at + `,"label":"Bar"`,
					at,
					at + `,"data":{},"type":null`,
					at + `,"data":{},"type":"sectionNode"`,
					at + `,"data":{},"size":"big"`,
					at + `,"data":{},"size":{"width":"3","height":4}`,
					at + `,"data":{"rowOffsets":"0"}`,
					at + `,"data":{"rowOffsets":{"0":"4"}}`,
					`"position":{"x":1,"y":2,"label":"Bar"},"data":{}`,
					at + `,"data":null`,
					`"position":[1,2]`,
					`"width":3`,
				} {
					others = append(others, `{"id":"`+id+`",`+rest+`}`)
				}
			}
			others = append(others, `{"id":"stage",`+at+`}`, `{"data":{}}`, `"note"`, `7`, `null`)
			// The forms the clients have written.
			zones := []string{
				`{"id":"` + gone + `",` + at + `,"data":{}}`,
				`{"id":"` + strings.ToUpper(gone) + `",` + at + `,"data":{"rowOffsets":{"0":4}}}`,
				`{"id":"` + gone + `",` + at + `,"data":{},"size":{"width":3,"height":4}}`,
			}
			save := func() {
				code, out := f.do(http.MethodPatch, plan+"/layout",
					`{"layoutJson":{"nodes":[`+strings.Join(append(zones, others...), ",")+`]}}`)
				require.Equal(t, http.StatusOK, code, out)
			}
			remove := func() {
				code, out := f.do(http.MethodDelete, plan+"/sections/"+gone, "")
				require.Equal(t, http.StatusNoContent, code, out)
			}
			if deleteFirst {
				remove()
				save()
			} else {
				save()
				remove()
			}
			var want any
			require.NoError(t, json.Unmarshal([]byte("["+strings.Join(others, ",")+"]"), &want))
			assert.Equal(t, want, stored(), "delete first: %v", deleteFirst)
		}
	})

	t.Run("a layout the database refuses is refused with or without a node to remove", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		plan := f.plan("single")
		code, out := f.do(http.MethodPatch, plan+"/layout", `{"layoutJson":{"meta":"before","nodes":[]}}`)
		require.Equal(t, http.StatusOK, code, out)
		stored := func() (layout string) {
			require.NoError(t, pool.QueryRow(ctx, `SELECT layout_json::text FROM seating_plans WHERE id = $1`, plan).Scan(&layout))
			return layout
		}
		stale := `{"id":"` + uuid.NewString() + `","position":{"x":1,"y":2},"data":{}}`
		for _, refused := range []string{
			`"\ud800":"stage"`,
			`"meta":"\u0000","meta":"valid"`,
		} {
			for _, nodes := range []string{``, stale} {
				before := stored()
				code, out := f.do(http.MethodPatch, plan+"/layout",
					`{"layoutJson":{`+refused+`,"nodes":[`+nodes+`]}}`)
				assert.Equal(t, http.StatusInternalServerError, code, "%s %q: %v", refused, nodes, out)
				assert.Equal(t, before, stored(), "%s %q", refused, nodes)
			}
		}
	})

	t.Run("a body with content after the JSON changes nothing", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		plan := f.plan("single")
		z := f.zone(plan, fmt.Sprintf(seated, "A", 1, 1))
		state := func() (out string) {
			require.NoError(t, pool.QueryRow(ctx, `
				SELECT concat_ws('|', p.name, p.layout_json::text,
				       (SELECT string_agg(name, ',' ORDER BY name) FROM sections WHERE plan_id = p.id),
				       (SELECT count(*) FROM audit_log WHERE resource = 'seating_plan:' || p.id::text))
				FROM seating_plans p WHERE p.id = $1`, plan).Scan(&out))
			return out
		}
		before := state()
		for _, call := range []struct{ method, path, body string }{
			{http.MethodPost, "/sections", `{"name":"B","type":"seated","rowCount":1,"columnCount":1}`},
			{http.MethodPatch, "/sections/" + z, `{"name":"B"}`},
			{http.MethodPost, "/sections/" + z + "/duplicate", `{"name":"B"}`},
			{http.MethodPatch, "/layout", `{"layoutJson":{"rows":1}}`},
			{http.MethodPut, "", `{"name":"B"}`},
		} {
			for _, tail := range []string{` {}`, ` garbage`, `}`} {
				code, out := f.do(call.method, plan+call.path, call.body+tail)
				assert.Equal(t, http.StatusBadRequest, code, "%s %s %q: %v", call.method, call.path, tail, out)
			}
		}
		assert.Equal(t, before, state())

		// White space after the value is part of a JSON document.
		code, out := f.do(http.MethodPatch, plan+"/sections/"+z, "{\"name\":\"B\"} \n")
		assert.Equal(t, http.StatusOK, code, out)
	})

	t.Run("a plan that is not a draft cannot switch to zone pricing with an unpriced zone", func(t *testing.T) {
		f := newZoneFixture(t, pool)
		const refusal = "every zone needs a price before activation: Unpriced"
		newPlan := func(status repository.PlanStatus) string {
			plan := f.plan("single")
			f.zone(plan, `{"name":"Priced","type":"seated","rowCount":1,"columnCount":1,"price":"5"}`)
			f.zone(plan, `{"name":"Unpriced","type":"seated","rowCount":1,"columnCount":1}`)
			_, err := pool.Exec(ctx, `UPDATE seating_plans SET status = $2 WHERE id = $1`, plan, status)
			require.NoError(t, err)
			return plan
		}
		mode := func(plan string) string {
			p, err := f.plans.FindByID(ctx, plan)
			require.NoError(t, err)
			return p.PricingMode
		}
		graphQL := func(plan string) map[string]any {
			body := fmt.Sprintf(`{"query":"mutation { updateSeatingPlan(id: \"%s\", input: {name: \"New\", pricingMode: \"section\"}) { id } }"}`, plan)
			_, out := f.serve(f.gql, f.owner, http.MethodPost, "/graphql", body)
			return out
		}
		const change = `{"name":"New","pricingMode":"section"}`

		for _, status := range []repository.PlanStatus{repository.PlanStatusActive, repository.PlanStatusInactive} {
			plan := newPlan(status)
			code, out := f.do(http.MethodPut, plan, change)
			assert.Equal(t, http.StatusUnprocessableEntity, code, out)
			assert.Equal(t, refusal, out["error"])
			assert.Contains(t, fmt.Sprint(out["unpricedSections"]), "Unpriced")
			gql := fmt.Sprint(graphQL(plan)["errors"])
			assert.Contains(t, gql, "unprocessable: "+refusal)
			assert.Contains(t, gql, "unpricedSections")
			assert.Equal(t, "single", mode(plan))
			assert.Equal(t, 1, f.count(`SELECT count(*) FROM seating_plans WHERE id = $1 AND name = 'Plan'`, plan), "nothing is written")
			assert.Zero(t, f.count(`SELECT count(*) FROM audit_log WHERE resource = $1 AND action = 'seating_plan.update'`, "seating_plan:"+plan))

			// Sending the mode a plan already has is not a change.
			_, err := pool.Exec(ctx, `UPDATE seating_plans SET pricing_mode = 'section' WHERE id = $1`, plan)
			require.NoError(t, err)
			code, out = f.do(http.MethodPut, plan, change)
			assert.Equal(t, http.StatusOK, code, out)
			if status == repository.PlanStatusInactive {
				// A paused plan already priced per zone resumes as before.
				code, out = f.do(http.MethodPost, plan+"/activate", "")
				assert.Equal(t, http.StatusOK, code, out)
			}
		}

		draft := newPlan(repository.PlanStatusDraft)
		code, out := f.do(http.MethodPut, draft, change)
		assert.Equal(t, http.StatusOK, code, "activation checks a draft: %v", out)

		priced := newPlan(repository.PlanStatusActive)
		_, err := pool.Exec(ctx, `UPDATE sections SET price_tier_id = (SELECT price_tier_id FROM sections WHERE plan_id = $1 AND price_tier_id IS NOT NULL LIMIT 1) WHERE plan_id = $1`, priced)
		require.NoError(t, err)
		assert.Contains(t, fmt.Sprint(graphQL(priced)["errors"]), repository.ErrModeLocked.Error())
		assert.Equal(t, "single", mode(priced))
	})
}

func TestZoneMigration_KeepsExistingDataAndOldWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, "postgres:16-alpine", tcpostgres.WithDatabase("venue_test"),
		tcpostgres.WithUsername("venue_user"), tcpostgres.WithPassword("venue_pass"), tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(ctx) })
	url, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)

	m, err := migrate.New("file://../internal/migrations", url)
	require.NoError(t, err)
	require.NoError(t, m.Migrate(10))
	pool, err := pgxpool.New(ctx, url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	var plan, tier string
	require.NoError(t, pool.QueryRow(ctx, `
		WITH v AS (INSERT INTO venues (organizer_id, name) VALUES (gen_random_uuid(), 'Old') RETURNING id, organizer_id)
		INSERT INTO seating_plans (venue_id, ticket_id, organizer_id, name)
		SELECT id, gen_random_uuid(), organizer_id, 'Old plan' FROM v RETURNING id`).Scan(&plan))
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO price_tiers (plan_id, name, price) VALUES ($1, 'VIP', 50) RETURNING id`, plan).Scan(&tier))
	// The statement the previous release uses to add a section.
	const oldInsert = `INSERT INTO sections (plan_id, name, type, row_count, column_count, price_tier_id, created_at)
		VALUES ($1, $2, 'seated', 1, 1, $3, $4)`
	_, err = pool.Exec(ctx, oldInsert, plan, "later", tier, time.Now())
	require.NoError(t, err)
	_, err = pool.Exec(ctx, oldInsert, plan, "earlier", nil, time.Now().Add(-time.Hour))
	require.NoError(t, err)

	require.NoError(t, migrations.Run(url, zap.NewNop()))

	sections := pgrepo.NewSectionRepo(pool)
	check := func() {
		zones, err := sections.ListSectionsByPlan(ctx, plan)
		require.NoError(t, err)
		require.Len(t, zones, 2)
		assert.Equal(t, "earlier", zones[0].Name, "existing rows keep their creation order")
		assert.Nil(t, zones[0].Price)
		assert.Zero(t, zones[0].DisplayOrder)
		require.NotNil(t, zones[1].Price)
		assert.Equal(t, "50.00", *zones[1].Price)
	}
	check()
	_, err = pool.Exec(ctx, oldInsert, plan, "old release after migrating", nil, time.Now())
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM sections WHERE name = 'old release after migrating'`)
	require.NoError(t, err)

	require.NoError(t, m.Migrate(10), "011 rolls back")
	require.NoError(t, m.Migrate(11))
	check()
}
