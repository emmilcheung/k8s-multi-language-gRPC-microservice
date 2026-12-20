package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acme/ticket-service/internal/cache"
	"github.com/acme/ticket-service/internal/repository"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcmongo "github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// These tests guard the CreateReservation path: what a reservation costs the
// MongoDB server (commands, index keys and documents examined), and that the
// inventory counters on the ticket always agree with the reservation ledger,
// including when the reservation insert fails after the counter was already
// incremented and must be compensated.
//
// Every run starts its own disposable single-node MongoDB replica set and never
// connects to a user-supplied host. TICKET_PERF=1 additionally prints the
// command-count / latency report used to compare builds; adding
// TICKET_PERF_PROFILE=1 records server work from the MongoDB profiler instead
// of latency (the profiler itself slows commands down).

// commandCounter counts commands sent to MongoDB, by name, for one database.
type commandCounter struct {
	db     string
	mu     sync.Mutex
	counts map[string]int
	sample map[string]bson.Raw // first command document seen per name, for explain
	// onStart, when set, runs for every counted command just before it is sent,
	// on the calling goroutine and outside the lock, so a test can change state
	// or cancel the request at an exact point of the reservation.
	onStart func(ctx context.Context, e *event.CommandStartedEvent)
}

var ignoredCommands = map[string]bool{
	"hello": true, "isMaster": true, "ismaster": true, "endSessions": true,
	"ping": true, "saslStart": true, "saslContinue": true, "buildInfo": true,
	"profile": true, "configureFailPoint": true, "drop": true, "explain": true,
}

func (c *commandCounter) monitor() *event.CommandMonitor {
	return &event.CommandMonitor{Started: func(ctx context.Context, e *event.CommandStartedEvent) {
		if e.DatabaseName != c.db || ignoredCommands[e.CommandName] {
			return
		}
		c.mu.Lock()
		c.counts[e.CommandName]++
		if _, ok := c.sample[e.CommandName]; !ok {
			c.sample[e.CommandName] = append(bson.Raw(nil), e.Command...)
		}
		hook := c.onStart
		c.mu.Unlock()
		if hook != nil {
			hook(ctx, e)
		}
	}}
}

func (c *commandCounter) reset() {
	c.mu.Lock()
	c.counts = map[string]int{}
	c.sample = map[string]bson.Raw{}
	c.mu.Unlock()
}

func (c *commandCounter) snapshot() (map[string]int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]int{}
	total := 0
	for k, v := range c.counts {
		out[k] = v
		total += v
	}
	return out, total
}

type reservationEnv struct {
	repo    *repository.MongoTicketRepository
	raw     *mongo.Database // same monitored client as repo, for assertions: its commands are counted too, so take count snapshots before reading state
	counter *commandCounter
	quota   cache.QuotaManager // nil when running Mongo-only
	rdb     *redis.Client      // nil when running Mongo-only
}

// startPerfMongo starts a disposable replica-set container and returns a
// direct-connection URI (see newRepoForReservationTests for why
// directConnection is required). Test commands are enabled so tests can inject
// faults with failCommand fail points.
func startPerfMongo(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	c, err := tcmongo.Run(ctx, "mongo:7", tcmongo.WithReplicaSet("rs0"),
		testcontainers.WithCmdArgs("--setParameter", "enableTestCommands=1"))
	require.NoError(t, err, "start MongoDB container")
	t.Cleanup(func() { _ = c.Terminate(ctx) })
	uri, err := c.ConnectionString(ctx)
	require.NoError(t, err)
	u, err := url.Parse(uri)
	require.NoError(t, err)
	q := u.Query()
	q.Del("replicaSet")
	q.Set("directConnection", "true")
	u.RawQuery = q.Encode()
	return u.String()
}

func newReservationEnv(t *testing.T, uri, db string, withRedis bool, extra ...repository.Option) *reservationEnv {
	t.Helper()
	ctx := context.Background()
	counter := &commandCounter{db: db, counts: map[string]int{}, sample: map[string]bson.Raw{}}

	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetMonitor(counter.monitor()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Disconnect(ctx) })

	env := &reservationEnv{counter: counter, raw: client.Database(db)}
	opts := extra
	if withRedis {
		mr := miniredis.RunT(t)
		env.rdb = redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = env.rdb.Close() })
		env.quota = cache.NewRedisQuotaManager(env.rdb)
		opts = append(opts, repository.WithQuotaManager(env.quota))
	}
	repo, err := repository.NewMongoTicketRepositoryWithClient(ctx, client, db, opts...)
	require.NoError(t, err)
	env.repo = repo
	return env
}

func (e *reservationEnv) seed(t *testing.T, id string, quota, maxPerUser int) {
	t.Helper()
	require.NoError(t, e.repo.Create(context.Background(), &repository.Ticket{
		ID: id, Title: "perf", Price: "10.00", UserID: "organizer-1", Quota: quota, MaxPerUser: maxPerUser,
	}))
	if e.quota != nil {
		require.NoError(t, e.quota.Seed(context.Background(), id, quota, true))
	}
}

func resvFor(id, ticketID, userID string, qty int) *repository.TicketReservation {
	exp := time.Now().UTC().Add(15 * time.Minute)
	return &repository.TicketReservation{
		ID: id, TicketID: ticketID, UserID: userID, Quantity: qty, ExpiresAt: &exp,
	}
}

// assertLedgerMatchesCounters verifies the persisted ticket totals equal what
// the reservation ledger says, and that no reservation document is duplicated
// or orphaned. wantReservations is the number of reservation documents expected.
func (e *reservationEnv) assertLedgerMatchesCounters(t *testing.T, ticketID string, quota, wantReservations int) {
	t.Helper()
	ctx := context.Background()

	var ticket repository.Ticket
	require.NoError(t, e.raw.Collection("tickets").FindOne(ctx, bson.M{"_id": ticketID}).Decode(&ticket))

	cur, err := e.raw.Collection("ticket_reservations").Find(ctx, bson.M{"ticketId": ticketID})
	require.NoError(t, err)
	var docs []repository.TicketReservation
	require.NoError(t, cur.All(ctx, &docs))

	seen := map[string]bool{}
	active := 0
	for _, d := range docs {
		assert.False(t, seen[d.ID], "duplicate reservation document %s", d.ID)
		seen[d.ID] = true
		if d.Status == repository.ReservationStatusReserved {
			active += d.Quantity
		}
	}
	assert.Len(t, docs, wantReservations, "reservation documents persisted")
	assert.Equal(t, active, ticket.Reserved, "ticket.reserved must equal the sum of RESERVED reservations")
	assert.LessOrEqual(t, ticket.Reserved+ticket.Sold, quota, "never oversold")
}

// ─── Realistic history fixtures ──────────────────────────────────────────────

const (
	histDocs         = 20000 // reservation documents on one ticket
	histUsers        = 4000  // distinct other buyers in that history
	histReserved     = 1500  // of which still RESERVED (other buyers)
	benchUsers       = 50    // buyers used by the benchmark; each has SOLD/RELEASED history only
	benchHistoryEach = 20
)

// seedHistoryTicket creates a ticket with a many-buyer reservation history and
// counters consistent with that ledger. soldOut makes the ticket fully booked;
// redisKey seeds the Redis availability key (when Redis is in use). Fixtures
// are deterministic so every build sees identical data.
func (e *reservationEnv) seedHistoryTicket(t *testing.T, id string, soldOut bool, redisKey bool) {
	t.Helper()
	ctx := context.Background()
	const maxPerUser = 10

	docs := make([]any, 0, 5000)
	flush := func() {
		if len(docs) == 0 {
			return
		}
		_, err := e.raw.Collection("ticket_reservations").InsertMany(ctx, docs)
		require.NoError(t, err)
		docs = docs[:0]
	}
	now := time.Now().UTC()
	reserved, sold := 0, 0
	add := func(n int, userID string, status repository.ReservationStatus) {
		d := bson.M{
			"_id": fmt.Sprintf("%s-h-%d", id, n), "ticketId": id, "userId": userID,
			"quantity": int32(1), "status": status, "createdAt": now, "updatedAt": now,
		}
		switch status {
		case repository.ReservationStatusReserved:
			d["expiresAt"] = now.Add(15 * time.Minute)
			reserved++
		case repository.ReservationStatusSold:
			d["orderId"] = fmt.Sprintf("order-%d", n)
			sold++
		}
		docs = append(docs, d)
		if len(docs) == cap(docs) {
			flush()
		}
	}
	n := 0
	for u := 0; u < benchUsers; u++ { // benchmark buyers: past purchases/releases, nothing active
		for k := 0; k < benchHistoryEach; k++ {
			status := repository.ReservationStatusSold
			if k%2 == 1 {
				status = repository.ReservationStatusReleased
			}
			add(n, fmt.Sprintf("u-%d", u), status)
			n++
		}
	}
	for i := 0; n < histDocs; n, i = n+1, i+1 {
		status := repository.ReservationStatusSold
		switch {
		case i < histReserved:
			status = repository.ReservationStatusReserved
		case i%3 == 0:
			status = repository.ReservationStatusReleased
		}
		add(n, fmt.Sprintf("h-%d", n%histUsers), status)
	}
	flush()

	quota := 100000
	if soldOut {
		quota = reserved + sold
	}
	require.NoError(t, e.repo.Create(ctx, &repository.Ticket{
		ID: id, Title: "history", Price: "10.00", UserID: "organizer-1", Quota: quota, MaxPerUser: maxPerUser,
	}))
	_, err := e.raw.Collection("tickets").UpdateOne(ctx, bson.M{"_id": id},
		bson.M{"$set": bson.M{"reserved": reserved, "sold": sold}})
	require.NoError(t, err)
	if e.quota != nil && redisKey {
		require.NoError(t, e.quota.Seed(ctx, id, quota-reserved-sold, true))
	}
}

// ─── Server-work profiling ───────────────────────────────────────────────────

type workRow struct {
	Op, Cmd            string
	Count              int
	Keys, Docs, Millis int64
	CollScans          int64
}

func (e *reservationEnv) profileStart(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, e.raw.RunCommand(ctx, bson.D{{Key: "profile", Value: 0}}).Err())
	_ = e.raw.Collection("system.profile").Drop(ctx)
	require.NoError(t, e.raw.RunCommand(ctx, bson.D{{Key: "profile", Value: 2}, {Key: "slowms", Value: 0}}).Err())
}

func (e *reservationEnv) profileStop(t *testing.T) map[string]*workRow {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, e.raw.RunCommand(ctx, bson.D{{Key: "profile", Value: 0}}).Err())
	cur, err := e.raw.Collection("system.profile").Find(ctx, bson.M{
		"ns": bson.M{"$in": bson.A{e.raw.Name() + ".tickets", e.raw.Name() + ".ticket_reservations"}},
	})
	require.NoError(t, err)
	var entries []bson.M
	require.NoError(t, cur.All(ctx, &entries))
	rows := map[string]*workRow{}
	num := func(v any) int64 {
		switch x := v.(type) {
		case int32:
			return int64(x)
		case int64:
			return x
		case float64:
			return int64(x)
		}
		return 0
	}
	for _, en := range entries {
		cmd, _ := en["command"].(bson.M)
		name := ""
		for _, k := range []string{"find", "aggregate", "update", "insert", "findAndModify", "count"} {
			if _, ok := cmd[k]; ok {
				name = k
			}
		}
		if name == "" {
			continue
		}
		key := fmt.Sprint(name, "@", en["ns"])
		r := rows[key]
		if r == nil {
			r = &workRow{Op: fmt.Sprint(en["op"]), Cmd: key}
			rows[key] = r
		}
		r.Count++
		r.Keys += num(en["keysExamined"])
		r.Docs += num(en["docsExamined"])
		r.Millis += num(en["millis"])
		if ps, _ := en["planSummary"].(string); strings.HasPrefix(ps, "COLLSCAN") {
			r.CollScans++
		}
	}
	return rows
}

// ─── Command-count / latency report ──────────────────────────────────────────

func nearestRank(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[idx]
}

type perfLine struct {
	Rev, Mode, Scenario string
	N                   int
	CmdsPerOp           float64
	ByCmd               map[string]float64
	P50us, P95us        int64
	Work                map[string]map[string]float64 `json:",omitempty"` // per command: calls/keys/docs/ms per op
	CollScans           int64                         `json:",omitempty"`
}

func report(t *testing.T, mode, scenario string, env *reservationEnv, ops int, lat []time.Duration, work map[string]*workRow) {
	t.Helper()
	counts, total := env.counter.snapshot()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	line := perfLine{
		Rev: os.Getenv("TICKET_PERF_REV"), Mode: mode, Scenario: scenario, N: ops,
		CmdsPerOp: float64(total) / float64(ops), ByCmd: map[string]float64{},
		P50us: nearestRank(lat, 0.50).Microseconds(), P95us: nearestRank(lat, 0.95).Microseconds(),
	}
	for k, v := range counts {
		line.ByCmd[k] = float64(v) / float64(ops)
	}
	if work != nil {
		line.Work = map[string]map[string]float64{}
		for _, r := range work {
			line.Work[r.Cmd] = map[string]float64{
				"calls": float64(r.Count) / float64(ops), "keys": float64(r.Keys) / float64(ops),
				"docs": float64(r.Docs) / float64(ops), "ms": float64(r.Millis) / float64(ops),
			}
			line.CollScans += r.CollScans
		}
	}
	b, err := json.Marshal(line)
	require.NoError(t, err)
	t.Logf("PERFJSON %s", b)
}

// runScenario runs op n times spread over par goroutines, times each call and
// reports command counts, nearest-rank latency and (optionally) server work.
func runScenario(t *testing.T, env *reservationEnv, mode, name string, n, par int, profile bool, op func(i int) error, check func(i int, err error)) {
	t.Helper()
	env.counter.reset()
	if profile {
		env.profileStart(t)
	}
	lat := make([]time.Duration, n)
	errs := make([]error, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < par; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				s := time.Now()
				errs[i] = op(i)
				lat[i] = time.Since(s)
			}
		}()
	}
	wg.Wait()
	var work map[string]*workRow
	if profile {
		work = env.profileStop(t)
	}
	for i, err := range errs {
		check(i, err)
	}
	report(t, mode, name, env, n, lat, work)
}

func TestReservationPerf_ShouldReportCommandCountsAndLatency(t *testing.T) {
	if os.Getenv("TICKET_PERF") != "1" {
		t.Skip("set TICKET_PERF=1 to run the reservation command-count report")
	}
	profile := os.Getenv("TICKET_PERF_PROFILE") == "1"
	uri := startPerfMongo(t)
	ctx := context.Background()

	for _, withRedis := range []bool{false, true} {
		mode := map[bool]string{false: "mongo-only", true: "redis+mongo"}[withRedis]
		env := newReservationEnv(t, uri, fmt.Sprintf("perf_%v", withRedis), withRedis)
		env.seedHistoryTicket(t, "hist", false, true)
		env.seedHistoryTicket(t, "soldhot", true, true)   // Redis agrees: available=0
		env.seedHistoryTicket(t, "soldcold", true, false) // Redis key absent: only Mongo knows

		// Successful reservations by buyers that have SOLD/RELEASED history.
		runScenario(t, env, mode, "success", 300, 1, profile, func(i int) error {
			return env.repo.CreateReservation(ctx, resvFor(fmt.Sprintf("ok-%d", i), "hist", fmt.Sprintf("u-%d", i%benchUsers), 1))
		}, func(i int, err error) { require.NoError(t, err) })

		// Duplicate retries of an already-successful reservation id.
		runScenario(t, env, mode, "duplicate-retry", 100, 1, profile, func(i int) error {
			return env.repo.CreateReservation(ctx, resvFor(fmt.Sprintf("ok-%d", i), "hist", fmt.Sprintf("u-%d", i%benchUsers), 1))
		}, func(i int, err error) { require.Error(t, err) })

		// Sold-out peak traffic: sequential and 8 concurrent clients.
		for _, tc := range []string{"soldhot", "soldcold"} {
			if !withRedis && tc == "soldhot" {
				continue // without Redis there is no hot/cold distinction
			}
			for _, par := range []int{1, 8} {
				runScenario(t, env, mode, fmt.Sprintf("%s-x%d", tc, par), 400, par, profile, func(i int) error {
					return env.repo.CreateReservation(ctx, resvFor(fmt.Sprintf("%s-so-%d-%d", tc, par, i), tc, fmt.Sprintf("u-%d", i%benchUsers), 1))
				}, func(i int, err error) { require.ErrorIs(t, err, repository.ErrInsufficientQuota) })
			}
		}

		// Contention: 20 tickets with one unit left; 32 buyers race for each.
		const rounds, par = 20, 32
		for r := 0; r < rounds; r++ {
			env.seed(t, fmt.Sprintf("cont-%d", r), 1, 1)
		}
		var wins atomic.Int32
		runScenario(t, env, mode, "contention-32", rounds*par, rounds*par, profile, func(i int) error {
			r, b := i/par, i%par
			err := env.repo.CreateReservation(ctx, resvFor(fmt.Sprintf("c-%d-%d", r, b), fmt.Sprintf("cont-%d", r), fmt.Sprintf("cu-%d", b), 1))
			if err == nil {
				wins.Add(1)
			}
			return err
		}, func(i int, err error) {})
		require.EqualValues(t, rounds, wins.Load(), "exactly one winner per round")
	}
}

// explainStats is what the server did for one explained command: summed over
// every stage, including sub-queries such as $lookup.
type explainStats struct {
	Keys, Docs, CollScans int64
	JSON                  []byte
}

// sumKey adds up every numeric field called key anywhere in a decoded JSON tree.
func sumKey(v any, key string) int64 {
	var total int64
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if n, ok := val.(float64); ok && k == key {
				total += int64(n)
			}
			total += sumKey(val, key)
		}
	case []any:
		for _, val := range x {
			total += sumKey(val, key)
		}
	}
	return total
}

// explainReservation runs CreateReservation once and explains, with
// executionStats, every explainable command it sent (keyed by command name).
func explainReservation(t *testing.T, env *reservationEnv, res *repository.TicketReservation) map[string]explainStats {
	t.Helper()
	ctx := context.Background()
	env.counter.reset()
	_ = env.repo.CreateReservation(ctx, res)
	env.counter.mu.Lock()
	samples := map[string]bson.Raw{}
	for k, v := range env.counter.sample {
		samples[k] = v
	}
	env.counter.mu.Unlock()

	out := map[string]explainStats{}
	for name, raw := range samples {
		if name == "insert" {
			continue // not explainable
		}
		cmd := bson.D{}
		elems, err := raw.Elements()
		require.NoError(t, err)
		for _, el := range elems {
			switch el.Key() {
			case "lsid", "$clusterTime", "$db", "txnNumber", "$readPreference", "readConcern":
				continue
			}
			cmd = append(cmd, bson.E{Key: el.Key(), Value: el.Value()})
		}
		var doc bson.M
		require.NoError(t, env.raw.RunCommand(ctx, bson.D{{Key: "explain", Value: cmd}, {Key: "verbosity", Value: "executionStats"}}).Decode(&doc), name)
		ej, err := bson.MarshalExtJSON(doc, false, false)
		require.NoError(t, err)
		var tree any
		require.NoError(t, json.Unmarshal(ej, &tree))
		out[name] = explainStats{
			Keys: sumKey(tree, "totalKeysExamined"), Docs: sumKey(tree, "totalDocsExamined"),
			CollScans: sumKey(tree, "collectionScans") + countCollScanStages(tree), JSON: ej,
		}
	}
	return out
}

func countCollScanStages(v any) int64 {
	var n int64
	switch x := v.(type) {
	case map[string]any:
		if x["stage"] == "COLLSCAN" {
			n++
		}
		for _, val := range x {
			n += countCollScanStages(val)
		}
	case []any:
		for _, val := range x {
			n += countCollScanStages(val)
		}
	}
	return n
}

// TestReservationPerf_ShouldExplainReservationQueries prints explain
// executionStats for the exact commands CreateReservation sends.
func TestReservationPerf_ShouldExplainReservationQueries(t *testing.T) {
	if os.Getenv("TICKET_PERF_EXPLAIN") != "1" {
		t.Skip("set TICKET_PERF_EXPLAIN=1 to print explain executionStats")
	}
	uri := startPerfMongo(t)
	for _, withRedis := range []bool{false, true} {
		mode := map[bool]string{false: "mongo-only", true: "redis+mongo"}[withRedis]
		env := newReservationEnv(t, uri, fmt.Sprintf("explain_%v", withRedis), withRedis)
		env.seedHistoryTicket(t, "hist", false, true)
		env.seedHistoryTicket(t, "soldout", true, false)
		for _, sc := range []struct{ name, ticket string }{{"success", "hist"}, {"sold-out", "soldout"}} {
			for name, st := range explainReservation(t, env, resvFor("explain-"+sc.name, sc.ticket, "u-1", 1)) {
				t.Logf("EXPLAIN %s %s %s keys=%d docs=%d collscans=%d %s", os.Getenv("TICKET_PERF_REV"), mode, sc.name+"/"+name, st.Keys, st.Docs, st.CollScans, st.JSON)
			}
		}
	}
}

// ─── Behaviour guards ─────────────────────────────────────────────────────────

func TestCreateReservation_ShouldGrantExactlyOne_WhenManyRequestLastTicketConcurrently(t *testing.T) {
	uri := startPerfMongo(t)
	for _, withRedis := range []bool{false, true} {
		t.Run(fmt.Sprintf("redis=%v", withRedis), func(t *testing.T) {
			env := newReservationEnv(t, uri, dbName(t.Name()), withRedis)
			env.seed(t, "last", 1, 1)

			const n = 40
			var ok, soldOut, other atomic.Int32
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					err := env.repo.CreateReservation(context.Background(),
						resvFor(fmt.Sprintf("r-%d", i), "last", fmt.Sprintf("u-%d", i), 1))
					switch err {
					case nil:
						ok.Add(1)
					case repository.ErrInsufficientQuota:
						soldOut.Add(1)
					default:
						other.Add(1)
					}
				}(i)
			}
			close(start)
			wg.Wait()

			assert.EqualValues(t, 1, ok.Load(), "exactly one buyer gets the last ticket")
			assert.EqualValues(t, n-1, soldOut.Load(), "everyone else sees ErrInsufficientQuota")
			assert.EqualValues(t, 0, other.Load())
			env.assertLedgerMatchesCounters(t, "last", 1, 1)
		})
	}
}

func TestCreateReservation_ShouldNotDoubleCount_WhenSameReservationIDIsRetried(t *testing.T) {
	uri := startPerfMongo(t)
	for _, withRedis := range []bool{false, true} {
		t.Run(fmt.Sprintf("redis=%v", withRedis), func(t *testing.T) {
			env := newReservationEnv(t, uri, dbName(t.Name()), withRedis)
			env.seed(t, "dup", 10, 5)
			ctx := context.Background()

			require.NoError(t, env.repo.CreateReservation(ctx, resvFor("same-id", "dup", "u-1", 2)))
			for i := 0; i < 3; i++ {
				// The retry fails at the insert (duplicate _id) after the counter
				// was incremented; the increment must be compensated. The caller
				// (gRPC layer) turns this into an idempotent success.
				err := env.repo.CreateReservation(ctx, resvFor("same-id", "dup", "u-1", 2))
				require.Error(t, err)
				assert.True(t, mongo.IsDuplicateKeyError(err), "retry must surface the duplicate-key error, got %v", err)
			}
			env.assertLedgerMatchesCounters(t, "dup", 10, 1)

			// A different buyer replaying someone else's id must not leak inventory either.
			err := env.repo.CreateReservation(ctx, resvFor("same-id", "dup", "u-2", 3))
			require.Error(t, err)
			env.assertLedgerMatchesCounters(t, "dup", 10, 1)
			if withRedis {
				avail, avErr := env.quota.Available(ctx, "dup")
				require.NoError(t, avErr)
				assert.Equal(t, 8, avail, "Redis availability must be restored after failed inserts")
			}
		})
	}
}

func TestCreateReservation_ShouldCompensate_WhenInsertFailsAfterCounterIncrement(t *testing.T) {
	uri := startPerfMongo(t)
	env := newReservationEnv(t, uri, dbName(t.Name()), false)
	env.seed(t, "comp", 3, 3)
	ctx := context.Background()

	require.NoError(t, env.repo.CreateReservation(ctx, resvFor("a", "comp", "u-1", 1)))
	// Concurrent duplicate-id attempts race the increment/compensate pairs
	// against a legitimate reservation for the last two tickets.
	var wg sync.WaitGroup
	var okLast atomic.Int32
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = env.repo.CreateReservation(ctx, resvFor("a", "comp", "u-1", 1))
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := env.repo.CreateReservation(ctx, resvFor("b", "comp", "u-2", 2)); err == nil {
			okLast.Add(1)
		}
	}()
	wg.Wait()

	// Transient inflation from an in-flight failed attempt may reject "b"; what
	// must hold afterwards is that every counter agrees with the ledger.
	env.assertLedgerMatchesCounters(t, "comp", 3, 1+int(okLast.Load()))
}

// A reservation must be decided by indexed lookups scoped to the ticket and
// buyer, however large the ticket's reservation history is. Explained rather
// than profiled: the profiler does not attribute work done inside $lookup.
func TestCreateReservation_ShouldNotScanReservationHistory_WhenTicketHasManyBuyers(t *testing.T) {
	uri := startPerfMongo(t)
	for _, withRedis := range []bool{false, true} {
		t.Run(fmt.Sprintf("redis=%v", withRedis), func(t *testing.T) {
			env := newReservationEnv(t, uri, dbName(t.Name()), withRedis)
			env.seedHistoryTicket(t, "hist", false, true)
			env.seedHistoryTicket(t, "soldout", true, false)

			for _, sc := range []struct{ name, ticket string }{{"success", "hist"}, {"sold-out", "soldout"}} {
				stats := explainReservation(t, env, resvFor("guard-"+sc.name, sc.ticket, "u-1", 1))
				require.NotEmpty(t, stats)
				for cmd, st := range stats {
					assert.Zero(t, st.CollScans, "%s %s: collection scan", sc.name, cmd)
					// A buyer has at most maxPerUser active reservations; examining
					// thousands of documents means the history is being walked.
					assert.LessOrEqual(t, st.Docs, int64(50), "%s %s: documents examined", sc.name, cmd)
					assert.LessOrEqual(t, st.Keys, int64(100), "%s %s: index keys examined", sc.name, cmd)
				}
			}
		})
	}
}
