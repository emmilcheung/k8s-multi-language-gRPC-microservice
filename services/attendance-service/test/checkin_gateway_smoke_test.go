package test

// Opt-in gateway smoke test for check-in authorization.
//
// It builds and boots a disposable stack (test/gateway/docker-compose.yml:
// real Kong, auth-service, Apollo router, user-service, ticket-service and
// attendance-service, each with its own throwaway database, Kafka and Redis)
// under a unique compose project, then drives everything over HTTP through
// Kong with identities created by the normal signup + signin flow. No identity
// or organizer header is injected: the user id comes from the JWT Kong
// verifies, and the only client header is the X-Organizer-Account selector a
// real client sends. AUTHZ_ENFORCED is "on" for the attendance and ticket
// services in this stack only.
//
//	ATTENDANCE_GATEWAY_SMOKE=1 go test ./test -run TestCheckIn_ThroughKong -count=1 -v -timeout 25m
//
// Simulated boundary: the orders.order.completed event that makes
// attendance-service issue credentials is published straight to the stack's
// Kafka (order-service and payment-service are not part of the stack).

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type gatewayStack struct {
	t       *testing.T
	project string
	compose string
	env     []string
	base    string
}

func randHex(t *testing.T, n int) string {
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}

func freeLocalPort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// startGatewayStack brings the stack up and registers its teardown. Every key
// is generated for this run and only passed through the compose process
// environment; nothing is written to disk.
func startGatewayStack(t *testing.T) *gatewayStack {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	composeFile, err := filepath.Abs(filepath.Join("gateway", "docker-compose.yml"))
	require.NoError(t, err)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	priv, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	pub, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	port := freeLocalPort(t)

	s := &gatewayStack{
		t:       t,
		project: "gwsmoke-" + randHex(t, 4),
		compose: composeFile,
		base:    fmt.Sprintf("http://127.0.0.1:%d", port),
	}
	s.env = append(os.Environ(),
		"SMOKE_RSA_PRIVATE_KEY="+string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: priv})),
		"SMOKE_RSA_PUBLIC_KEY="+string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub})),
		"SMOKE_X_USER_ID_SIGNING_KEY="+randHex(t, 32),
		"SMOKE_QR_SIGNING_KEY="+randHex(t, 32),
		"SMOKE_JWT_SECRET="+randHex(t, 16),
		"SMOKE_KONG_PORT="+strconv.Itoa(port),
	)

	// Teardown removes only this project's containers, network, anonymous
	// volumes and locally built images. It runs even when the test fails.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		out, err := s.run(ctx, nil, "down", "-v", "--remove-orphans", "--rmi", "local")
		if err != nil {
			t.Logf("teardown of compose project %s failed: %v\n%s", s.project, err, out)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	out, err := s.run(ctx, nil, "up", "-d", "--build", "--wait", "--wait-timeout", "900")
	require.NoError(t, err, "stack did not become healthy:\n%s", out)
	t.Logf("stack %s healthy; Kong at %s", s.project, s.base)
	return s
}

func (s *gatewayStack) run(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"compose", "-p", s.project, "-f", s.compose}, args...)...)
	cmd.Env = s.env
	cmd.Stdin = stdin
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	return buf.String(), err
}

func (s *gatewayStack) exec(stdin io.Reader, args ...string) string {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := s.run(ctx, stdin, append([]string{"exec", "-T"}, args...)...)
	require.NoError(s.t, err, "compose exec %v:\n%s", args, out)
	return out
}

// sql runs one query against the attendance database inside its container.
func (s *gatewayStack) sql(q string) string {
	s.t.Helper()
	return strings.TrimSpace(s.exec(nil, "postgres-attendance", "psql", "-U", "attendance_user", "-d", "attendance_db", "-tAc", q))
}

func (s *gatewayStack) sqlInt(q string) int {
	s.t.Helper()
	n, err := strconv.Atoi(s.sql(q))
	require.NoError(s.t, err)
	return n
}

// ticketAccount reads the owning account ticket-service persisted for an event.
func (s *gatewayStack) ticketAccount(ticketID string) string {
	s.t.Helper()
	out := s.exec(nil, "mongodb", "mongosh", "--quiet", "-u", "smoke_mongo", "-p", "smoke_mongo_pw",
		"--authenticationDatabase", "admin", "tickets", "--eval",
		fmt.Sprintf(`print(db.tickets.findOne({_id: %q}).accountId)`, ticketID))
	return strings.TrimSpace(out)
}

var decisionLine = regexp.MustCompile(`^authz_decisions_total\{mode="([^"]*)",reason="([^"]*)",result="([^"]*)"\} (\S+)$`)

// decisions returns attendance-service's authz decision counters as
// "mode/result/reason" -> count, read from its own /metrics endpoint.
func (s *gatewayStack) decisions() map[string]int {
	s.t.Helper()
	out := s.exec(nil, "attendance-service", "wget", "-qO-", "http://localhost:3007/metrics")
	m := map[string]int{}
	for _, line := range strings.Split(out, "\n") {
		if g := decisionLine.FindStringSubmatch(line); g != nil {
			f, err := strconv.ParseFloat(g[4], 64)
			require.NoError(s.t, err)
			m[g[1]+"/"+g[3]+"/"+g[2]] = int(f)
		}
	}
	return m
}

func diff(before, after map[string]int) map[string]int {
	d := map[string]int{}
	for k, v := range after {
		if v-before[k] != 0 {
			d[k] = v - before[k]
		}
	}
	return d
}

// client is one signed-in user: a cookie jar holding the token Kong verifies.
type client struct {
	s      *gatewayStack
	email  string
	userID string
	http   *http.Client
}

// newUser signs up, then signs in, through Kong. The user id is read from the
// verified JWT the login returned, never supplied by the test as a header.
func (s *gatewayStack) newUser(label string) *client {
	s.t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(s.t, err)
	c := &client{s: s, email: label + "-" + randHex(s.t, 3) + "@smoke.test", http: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
	body := map[string]string{"email": c.email, "password": "Smoke-" + randHex(s.t, 6) + "-Pw1!"}
	for _, path := range []string{"/api/users/signup", "/api/users/signin"} {
		status, out := c.do(http.MethodPost, path, body, nil)
		require.Less(s.t, status, 300, "%s: %s", path, out)
	}
	base, _ := url.Parse(s.base)
	for _, ck := range jar.Cookies(base) {
		if ck.Name == "token" {
			parts := strings.Split(ck.Value, ".")
			require.Len(s.t, parts, 3)
			raw, err := base64.RawURLEncoding.DecodeString(parts[1])
			require.NoError(s.t, err)
			var claims struct {
				Sub string `json:"sub"`
			}
			require.NoError(s.t, json.Unmarshal(raw, &claims))
			c.userID = claims.Sub
		}
	}
	require.NotEmpty(s.t, c.userID, "signin did not return a token cookie")
	return c
}

func (c *client) do(method, path string, body any, headers map[string]string) (int, string) {
	c.s.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(c.s.t, err)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.s.base+path, rdr)
	require.NoError(c.s.t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	require.NoError(c.s.t, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	require.NoError(c.s.t, err)
	return resp.StatusCode, string(out)
}

// gql posts a GraphQL operation through Kong and the Apollo router and
// returns the data payload, failing on transport, GraphQL or userErrors.
func (c *client) gql(query string, vars map[string]any, account string) map[string]json.RawMessage {
	c.s.t.Helper()
	h := map[string]string{}
	if account != "" {
		h["X-Organizer-Account"] = account
	}
	status, out := c.do(http.MethodPost, "/graphql", map[string]any{"query": query, "variables": vars}, h)
	require.Equal(c.s.t, http.StatusOK, status, out)
	var resp struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []json.RawMessage          `json:"errors"`
	}
	require.NoError(c.s.t, json.Unmarshal([]byte(out), &resp))
	require.Empty(c.s.t, resp.Errors, out)
	for name, raw := range resp.Data {
		var p struct {
			UserErrors []struct{ Message string } `json:"userErrors"`
		}
		_ = json.Unmarshal(raw, &p)
		require.Empty(c.s.t, p.UserErrors, "%s: %s", name, raw)
	}
	return resp.Data
}

func (c *client) createAccount(name string) string {
	c.s.t.Helper()
	d := c.gql(`mutation($n:String!){createOrganizerAccount(input:{name:$n}){account{id} userErrors{message}}}`,
		map[string]any{"n": name}, "")
	var p struct {
		Account struct{ ID string } `json:"account"`
	}
	require.NoError(c.s.t, json.Unmarshal(d["createOrganizerAccount"], &p))
	require.NotEmpty(c.s.t, p.Account.ID)
	return p.Account.ID
}

// addDoorStaff invites staff by email as DOOR_STAFF, has them accept with the
// token from the accept link, then scopes them to exactly the given events.
func (c *client) addDoorStaff(account string, staff *client, eventIDs ...string) {
	c.s.t.Helper()
	d := c.gql(`mutation($a:ID!,$e:String!){inviteMember(input:{accountId:$a,email:$e,role:DOOR_STAFF}){acceptLink userErrors{message}}}`,
		map[string]any{"a": account, "e": staff.email}, account)
	var inv struct {
		AcceptLink string `json:"acceptLink"`
	}
	require.NoError(c.s.t, json.Unmarshal(d["inviteMember"], &inv))
	u, err := url.Parse(inv.AcceptLink)
	require.NoError(c.s.t, err)
	token := u.Query().Get("token")
	require.NotEmpty(c.s.t, token, inv.AcceptLink)
	staff.gql(`mutation($t:String!){acceptInvitation(token:$t){role userErrors{message}}}`, map[string]any{"t": token}, "")
	c.gql(`mutation($a:ID!,$u:ID!,$e:[ID!]!){setDoorStaffEvents(input:{accountId:$a,userId:$u,eventIds:$e}){member{userId} userErrors{message}}}`,
		map[string]any{"a": account, "u": staff.userID, "e": eventIDs}, account)
}

// createEvent creates a ticket (the event id check-in uses) owned by account.
func (c *client) createEvent(account, title string) string {
	c.s.t.Helper()
	status, out := c.do(http.MethodPost, "/api/tickets", map[string]any{
		"title": title, "price": "10.00", "quota": 10, "maxPerUser": 2,
		"event": map[string]any{"title": title, "startsAt": "2027-01-01T10:00:00Z"},
	}, map[string]string{"X-Organizer-Account": account})
	require.Equal(c.s.t, http.StatusCreated, status, out)
	var t struct {
		ID string `json:"id"`
	}
	require.NoError(c.s.t, json.Unmarshal([]byte(out), &t))
	// QR admission must be on for the event, set by its organizer.
	status, out = c.do(http.MethodPatch, "/api/attendance/events/"+t.ID+"/settings",
		map[string]any{"requireQrForEntry": true}, map[string]string{"X-Organizer-Account": account})
	require.Equal(c.s.t, http.StatusOK, status, out)
	return t.ID
}

// issueCredential simulates order-service: it publishes orders.order.completed
// for the buyer, then waits for the credential the buyer's pass returns.
func (s *gatewayStack) issueCredential(buyer *client, eventID string) (credentialID, qrToken string) {
	s.t.Helper()
	evt, err := json.Marshal(map[string]any{
		"specversion": "1.0", "type": "orders.order.completed", "source": "gateway-smoke",
		"id": uuid.NewString(), "time": time.Now().UTC().Format(time.RFC3339),
		"datacontenttype": "application/json",
		"data":            map[string]any{"orderId": uuid.NewString(), "userId": buyer.userID, "ticketId": eventID, "quantity": 1, "version": 1},
	})
	require.NoError(s.t, err)
	s.exec(bytes.NewReader(append(evt, '\n')), "kafka", "kafka-console-producer", "--bootstrap-server", "kafka:9092", "--topic", "orders.order.completed")

	deadline := time.Now().Add(90 * time.Second)
	for {
		status, out := buyer.do(http.MethodGet, "/api/attendance/tickets/"+eventID, nil, nil)
		if status == http.StatusOK {
			var raw struct {
				ID      string `json:"id"`
				QRToken string `json:"qrToken"`
				Status  string `json:"status"`
			}
			require.NoError(s.t, json.Unmarshal([]byte(out), &raw))
			require.Equal(s.t, "ISSUED", raw.Status)
			return raw.ID, raw.QRToken
		}
		require.True(s.t, time.Now().Before(deadline), "credential for event %s never issued (last %d: %s)", eventID, status, out)
		time.Sleep(2 * time.Second)
	}
}

func TestCheckIn_ThroughKong(t *testing.T) {
	if os.Getenv("ATTENDANCE_GATEWAY_SMOKE") != "1" {
		t.Skip("set ATTENDANCE_GATEWAY_SMOKE=1 to run the Kong gateway smoke test (needs Docker)")
	}
	s := startGatewayStack(t)

	// Identities, all through signup + signin at the gateway.
	ownerA := s.newUser("owner-a")
	ownerB := s.newUser("owner-b")
	staffA := s.newUser("staff-a")
	staffB := s.newUser("staff-b")
	outsider := s.newUser("outsider")
	buyer := s.newUser("buyer")

	accA := ownerA.createAccount("Smoke A")
	accB := ownerB.createAccount("Smoke B")
	require.NotEqual(t, accA, accB)

	// One event and one unused credential per scenario, so each outcome is
	// read off its own rows.
	evAllowed := ownerA.createEvent(accA, "A assigned")
	evWrongEvent := ownerA.createEvent(accA, "A other event")
	evNonMember := ownerA.createEvent(accA, "A non-member")
	evBStaffOwnHeader := ownerA.createEvent(accA, "A, B staff naming B")
	evBStaffAHeader := ownerA.createEvent(accA, "A, B staff naming A")
	evB := ownerB.createEvent(accB, "B own event")

	// ticket-service persisted the owning account the check-in will look up.
	for ev, acc := range map[string]string{evAllowed: accA, evWrongEvent: accA, evNonMember: accA, evBStaffOwnHeader: accA, evBStaffAHeader: accA, evB: accB} {
		require.Equal(t, acc, s.ticketAccount(ev), "ticket-service owner for %s", ev)
	}

	// staffA is door staff of A scoped to evAllowed only; staffB of B scoped to evB only.
	ownerA.addDoorStaff(accA, staffA, evAllowed)
	ownerB.addDoorStaff(accB, staffB, evB)

	events := []string{evAllowed, evWrongEvent, evNonMember, evBStaffOwnHeader, evBStaffAHeader, evB}
	credID, qr := map[string]string{}, map[string]string{}
	for _, ev := range events {
		credID[ev], qr[ev] = s.issueCredential(buyer, ev)
	}
	require.Equal(t, 6, s.sqlInt(`SELECT COUNT(*) FROM admission_credentials WHERE status = 'ISSUED'`))
	require.Equal(t, 0, s.sqlInt(`SELECT COUNT(*) FROM scan_events`))

	checkIn := func(who *client, account, ev string) (int, string, map[string]int) {
		before := s.decisions()
		status, out := who.do(http.MethodPost, "/api/attendance/scan/check-in",
			map[string]any{"token": qr[ev], "eventId": ev, "deviceId": "smoke-gate"},
			map[string]string{"X-Organizer-Account": account})
		return status, out, diff(before, s.decisions())
	}
	admitted := func(ev string) int {
		return s.sqlInt(fmt.Sprintf(`SELECT COUNT(*) FROM scan_events WHERE event_id = '%s' AND result = 'ADMITTED'`, ev))
	}
	status := func(ev string) string {
		return s.sql(fmt.Sprintf(`SELECT status FROM admission_credentials WHERE id = '%s'`, credID[ev]))
	}
	assertDenied := func(ev string) {
		t.Helper()
		require.Equal(t, 0, admitted(ev), "denied check-in must not admit")
		require.Equal(t, 0, s.sqlInt(fmt.Sprintf(`SELECT COUNT(*) FROM scan_events WHERE event_id = '%s'`, ev)), "denied check-in must write no scan row")
		require.Equal(t, "ISSUED", status(ev), "denied check-in must not consume the credential")
	}
	assertAdmitted := func(ev string, scanner *client) {
		t.Helper()
		require.Equal(t, 1, admitted(ev))
		require.Equal(t, 1, s.sqlInt(fmt.Sprintf(`SELECT COUNT(*) FROM scan_events WHERE event_id = '%s'`, ev)))
		require.Equal(t, "USED", status(ev))
		require.Equal(t, scanner.userID, s.sql(fmt.Sprintf(`SELECT scanner_user_id::text FROM scan_events WHERE event_id = '%s'`, ev)),
			"scan row must carry the scanner identity Kong derived from the JWT")
	}

	t.Run("door staff assigned to A admits the valid ticket on the assigned event", func(t *testing.T) {
		st, out, d := checkIn(staffA, accA, evAllowed)
		require.Equal(t, http.StatusOK, st, out)
		require.Contains(t, out, `"result":"valid"`)
		require.Contains(t, out, `"status":"USED"`)
		assertAdmitted(evAllowed, staffA)
		require.Equal(t, map[string]int{"on/allow/allowed": 1}, d, "one real permission check, answered allow")
	})

	t.Run("same staff on another event in the same account is denied", func(t *testing.T) {
		st, out, d := checkIn(staffA, accA, evWrongEvent)
		require.Equal(t, http.StatusForbidden, st, out)
		assertDenied(evWrongEvent)
		require.Equal(t, map[string]int{"on/deny/out_of_scope": 1}, d)
	})

	t.Run("a non-member of A is denied", func(t *testing.T) {
		st, out, d := checkIn(outsider, accA, evNonMember)
		require.Equal(t, http.StatusForbidden, st, out)
		assertDenied(evNonMember)
		require.Equal(t, map[string]int{"on/deny/not_member": 1}, d)
	})

	t.Run("staff of B is denied on an A event when naming A", func(t *testing.T) {
		st, out, d := checkIn(staffB, accA, evBStaffAHeader)
		require.Equal(t, http.StatusForbidden, st, out)
		assertDenied(evBStaffAHeader)
		require.Equal(t, map[string]int{"on/deny/not_member": 1}, d)
	})

	t.Run("staff of B is denied on an A event when naming B, before any permission check", func(t *testing.T) {
		st, out, d := checkIn(staffB, accB, evBStaffOwnHeader)
		require.Equal(t, http.StatusForbidden, st, out)
		assertDenied(evBStaffOwnHeader)
		require.Empty(t, d, "selector differs from the event's owning account, so no permission request is made")
	})

	t.Run("staff of B admits the valid ticket on their own event", func(t *testing.T) {
		st, out, d := checkIn(staffB, accB, evB)
		require.Equal(t, http.StatusOK, st, out)
		assertAdmitted(evB, staffB)
		require.Equal(t, map[string]int{"on/allow/allowed": 1}, d)
	})

	t.Run("totals: two admissions, two consumptions, four credentials untouched", func(t *testing.T) {
		require.Equal(t, 2, s.sqlInt(`SELECT COUNT(*) FROM scan_events`))
		require.Equal(t, 2, s.sqlInt(`SELECT COUNT(*) FROM scan_events WHERE result = 'ADMITTED'`))
		require.Equal(t, 2, s.sqlInt(`SELECT COUNT(*) FROM admission_credentials WHERE status = 'USED'`))
		require.Equal(t, 4, s.sqlInt(`SELECT COUNT(*) FROM admission_credentials WHERE status = 'ISSUED'`))
	})
}
