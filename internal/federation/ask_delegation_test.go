package federation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/mux"

	"github.com/tributary-ai-services/tas-mcp/internal/identity"
)

// askReadTool is the read tool the Ask fixtures allow.
const askReadTool = "query"

// askVerifyToken plays MCP_DELEGATION_VERIFY_TOKEN.
const askVerifyToken = "verify-0123456789abcdef0123456789abcdef"

const (
	askToken      = "ask-0123456789abcdef0123456789abcdef-secret"
	askTenantA    = "6f1d2e3f-0000-4000-8000-00000000000a" // the header uuid of tenantA
	askTenantB    = "6f1d2e3f-0000-4000-8000-00000000000b" // the header uuid of tenantB
	askConnA      = "11111111-0000-4000-8000-00000000000a"
	askConnB      = "11111111-0000-4000-8000-00000000000b"
	askConnStaleA = "11111111-0000-4000-8000-0000000000ff"
)

// fakeAskVerifier plays aiqg-dashboard-be: userA is an org member of tenantA
// only; tenantA's connection askConnA on srvPlat is consented for the "query"
// tool; tenantB's askConnB is not consented. It records what it was asked.
type fakeAskVerifier struct {
	mu    sync.Mutex
	calls []AskReadRequest
	down  bool
	// grantConn, when set, is the connection the grant names instead.
	grantConn string
	// grantVersion is the credential generation the grant names ("1" if empty).
	grantVersion string
}

func (f *fakeAskVerifier) VerifyRead(_ context.Context, in *AskReadRequest) (*AskReadGrant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, *in)
	if f.down {
		return nil, ErrDelegationUnavailable
	}
	if in.UserSub != userA || in.TenantID != askTenantA {
		return nil, &DelegationRefusal{Code: "not_a_member"}
	}
	if in.ConnectionID != askConnA && in.ConnectionID != askConnStaleA || in.ServerID != srvPlat {
		return nil, &DelegationRefusal{Code: "connection_not_found"}
	}
	if in.Tool != askReadTool {
		return nil, &DelegationRefusal{Code: "tool_not_allowed"}
	}
	conn := in.ConnectionID
	if f.grantConn != "" {
		conn = f.grantConn
	}
	ver := f.grantVersion
	if ver == "" {
		ver = "1"
	}
	return &AskReadGrant{TenantID: tenantA, UserSub: in.UserSub, ConnectionID: conn, ConnectionVersion: ver}, nil
}

type askEnv struct {
	*connEnv
	ver  *fakeAskVerifier
	ask  http.Handler // the Ask listener
	dlg  http.Handler // aether-be's delegated listener
	main http.Handler
}

func newAskEnv(t *testing.T) *askEnv {
	t.Helper()
	e := newConnEnv(t)
	ver := &fakeAskVerifier{}
	ad, err := NewAskDelegation(askToken, adminToken, delegateToken, askVerifyToken, ver)
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDelegation(delegateToken, "aether-be", adminToken, &fakeDelegationVerifier{})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHTTPHandlers(e.m, e.log)
	h.SetIdentityResolver(&identity.Resolver{Validator: fakeValidator{tokenA: tenantA, tokenB: tenantB, tokenC: tenantC}})
	h.SetAskDelegation(ad)
	h.SetDelegation(d)
	r := mux.NewRouter()
	h.RegisterRoutes(r)
	return &askEnv{connEnv: e, ver: ver, ask: h.AskHandler(), dlg: h.DelegatedHandler(), main: RefuseDelegateHeaders(true, r)}
}

// send POSTs a tools/call for srvPlat, the one server the Ask fixtures use.
func (e *askEnv) send(t *testing.T, to http.Handler, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/federation/servers/"+srvPlat+"/invoke", bytes.NewBufferString(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	to.ServeHTTP(rec, req)
	e.bodies = append(e.bodies, rec.Body.String())
	return rec
}

func askHeaders(tenant, user, conn string) map[string]string {
	return map[string]string{DelegateTokenHeader: askToken, OnBehalfOfTenantHeader: tenant,
		OnBehalfOfUserHeader: user, ExpectedConnectionHeader: conn}
}

func (e *askEnv) setConns() {
	e.res.set(tenantA, srvPlat, headerConn(askConnA, secretA))
	e.res.set(tenantB, srvPlat, headerConn(askConnB, secretB))
}

// A verified read runs on the tenant's own connection, is attributed to the
// tenant and the asking user, and the verifier saw the server, tool and
// arguments.
func TestAskRead_VerifiedReadInjectsOwnTenantConnection(t *testing.T) {
	e := newAskEnv(t)
	e.setConns()
	rec := e.send(t, e.ask, callBody(askReadTool, map[string]interface{}{"sql": "select 1"}), askHeaders(askTenantA, userA, askConnA))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	if got := e.up.lastSeen(t).Auth; got != "Bearer "+secretA {
		t.Fatalf("upstream auth = %q, want tenant A's connection", got)
	}
	id := e.obs.recs[len(e.obs.recs)-1].Identity
	if id == nil || id.Result != identity.ResultAskDelegated || id.TenantID != tenantA || id.UserID != userA || id.DelegatedBy != AskDelegateName {
		t.Fatalf("identity = %+v", id)
	}
	if len(e.ver.calls) != 1 {
		t.Fatalf("verify calls = %d", len(e.ver.calls))
	}
	c := e.ver.calls[0]
	if c.ServerID != srvPlat || c.Tool != askReadTool || c.ConnectionID != askConnA || !strings.Contains(string(c.Arguments), "select 1") {
		t.Fatalf("verify was asked %+v", c)
	}
	// Every call is verified again: nothing is cached.
	e.send(t, e.ask, callBody(askReadTool, nil), askHeaders(askTenantA, userA, askConnA))
	if len(e.ver.calls) != 2 {
		t.Fatalf("verify calls = %d, want 2 (no cache)", len(e.ver.calls))
	}
}

// Cross-tenant and unconsented reads: refused before any connection is
// resolved or any server is reached.
func TestAskRead_RefusalsReachNothing(t *testing.T) {
	e := newAskEnv(t)
	e.setConns()
	upBefore, resBefore := e.up.count(), e.res.calls

	cases := []struct {
		name string
		hdr  map[string]string
		body string
		want int
	}{
		{"user of A names tenant B", askHeaders(askTenantB, userA, askConnB), callBody(askReadTool, nil), http.StatusForbidden},
		{"user of A names B's connection", askHeaders(askTenantA, userA, askConnB), callBody(askReadTool, nil), http.StatusForbidden},
		{"not a member", askHeaders(askTenantA, userNotMember, askConnA), callBody(askReadTool, nil), http.StatusForbidden},
		{"tool not on the allowlist", askHeaders(askTenantA, userA, askConnA), callBody("drop_table", nil), http.StatusForbidden},
		{"tools/list", askHeaders(askTenantA, userA, askConnA), listBody, http.StatusForbidden},
		{"aether-be's credential", func() map[string]string {
			h := askHeaders(askTenantA, userA, askConnA)
			h[DelegateTokenHeader] = delegateToken
			return h
		}(), callBody(askReadTool, nil), http.StatusForbidden},
		{"wrong credential", func() map[string]string {
			h := askHeaders(askTenantA, userA, askConnA)
			h[DelegateTokenHeader] = askToken + "x"
			return h
		}(), callBody(askReadTool, nil), http.StatusForbidden},
		{"no connection header", func() map[string]string {
			h := askHeaders(askTenantA, userA, askConnA)
			delete(h, ExpectedConnectionHeader)
			return h
		}(), callBody(askReadTool, nil), http.StatusBadRequest},
		{"tenant not a uuid", askHeaders(tenantA, userA, askConnA), callBody(askReadTool, nil), http.StatusBadRequest},
		{"an org header", func() map[string]string {
			h := askHeaders(askTenantA, userA, askConnA)
			h[OnBehalfOfOrgHeader] = orgA
			return h
		}(), callBody(askReadTool, nil), http.StatusBadRequest},
		{"TAS-Auth too", func() map[string]string {
			h := askHeaders(askTenantA, userA, askConnA)
			h["TAS-Auth"] = tokenA
			return h
		}(), callBody(askReadTool, nil), http.StatusBadRequest},
		{"admin token too", func() map[string]string {
			h := askHeaders(askTenantA, userA, askConnA)
			h[AdminTokenHeader] = adminToken
			return h
		}(), callBody(askReadTool, nil), http.StatusBadRequest},
		{"no credential", map[string]string{OnBehalfOfTenantHeader: askTenantA}, callBody(askReadTool, nil), http.StatusForbidden},
	}
	for _, c := range cases {
		if rec := e.send(t, e.ask, c.body, c.hdr); rec.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.want)
		}
	}
	if e.up.count() != upBefore {
		t.Fatal("a refused Ask read reached the upstream server")
	}
	if e.res.calls != resBefore {
		t.Fatal("a refused Ask read resolved a connection")
	}
	for _, b := range e.bodies {
		if strings.Contains(b, secretA) || strings.Contains(b, secretB) || strings.Contains(b, askToken) {
			t.Fatalf("a refusal leaked a secret: %q", b)
		}
	}
}

// A verify outage fails closed with 503 and reaches nothing.
func TestAskRead_VerifyOutageIs503(t *testing.T) {
	e := newAskEnv(t)
	e.setConns()
	e.ver.down = true
	if rec := e.send(t, e.ask, callBody(askReadTool, nil), askHeaders(askTenantA, userA, askConnA)); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", rec.Code)
	}
	if e.up.count() != 0 {
		t.Fatal("reached upstream")
	}
}

// The grant binds the read to a connection; if the tenant's stored
// connection is another one (replaced since consent), the read is a 409.
func TestAskRead_ReplacedConnectionIs409(t *testing.T) {
	e := newAskEnv(t)
	e.setConns()
	rec := e.send(t, e.ask, callBody(askReadTool, nil), askHeaders(askTenantA, userA, askConnStaleA))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d %s, want 409", rec.Code, rec.Body)
	}
	if e.up.count() != 0 {
		t.Fatal("reached upstream")
	}
}

// A rotation between verify and resolve: the grant names generation 2, the
// proxy would inject generation 1 (its cache), so nothing is injected (409).
func TestAskRead_OtherCredentialGenerationIs409(t *testing.T) {
	e := newAskEnv(t)
	e.setConns()
	e.ver.grantVersion = "2"
	rec := e.send(t, e.ask, callBody(askReadTool, nil), askHeaders(askTenantA, userA, askConnA))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d %s, want 409", rec.Code, rec.Body)
	}
	if e.up.count() != 0 {
		t.Fatal("reached upstream")
	}
}

// One resolve per call: a rotation that lands between the expected-version
// check and building the injection (a cache expiry or flush) cannot inject
// the new, unconsented credential. The call runs on the generation that was
// checked, and resolves once.
func TestAskRead_ResolvesOnceSoARotationCannotSlipIn(t *testing.T) {
	e := newAskEnv(t)
	e.setConns()
	e.res.afterResolve = func(f *fakeResolver) {
		rotated := headerConn(askConnA, "rotated-secret")
		rotated.Version = "2"
		f.conns[connKey(tenantA, srvPlat)] = rotated
		f.afterResolve = nil
	}
	before := e.res.calls
	rec := e.send(t, e.ask, callBody(askReadTool, nil), askHeaders(askTenantA, userA, askConnA))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	if got := e.up.lastSeen(t).Auth; got != "Bearer "+secretA {
		t.Fatalf("injected %q, want the checked generation's credential", got)
	}
	if n := e.res.calls - before; n != 1 {
		t.Fatalf("resolved %d times, want 1", n)
	}
	// The next call sees the rotation, and the grant (version 1) is refused.
	rec = e.send(t, e.ask, callBody(askReadTool, nil), askHeaders(askTenantA, userA, askConnA))
	if rec.Code != http.StatusConflict {
		t.Fatalf("after rotation: status %d, want 409", rec.Code)
	}
}

// The Ask credential is refused on the main listener and on aether-be's
// delegated listener; the Ask listener serves invoke only.
func TestAskRead_OnlyOnItsOwnListener(t *testing.T) {
	e := newAskEnv(t)
	e.setConns()
	if rec := e.send(t, e.main, callBody(askReadTool, nil), askHeaders(askTenantA, userA, askConnA)); rec.Code != http.StatusForbidden {
		t.Fatalf("main listener = %d", rec.Code)
	}
	h := askHeaders(askTenantA, userA, askConnA)
	h[OnBehalfOfOrgHeader] = orgA
	if rec := e.send(t, e.dlg, callBody(askReadTool, nil), h); rec.Code != http.StatusForbidden {
		t.Fatalf("delegated listener = %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/federation/servers", http.NoBody)
	req.Header.Set(DelegateTokenHeader, askToken)
	rec := httptest.NewRecorder()
	e.ask.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("other route on the Ask listener = %d", rec.Code)
	}
	if e.up.count() != 0 {
		t.Fatal("reached upstream")
	}
}

// With only the Ask credential on, the main listener still refuses the header.
func TestRefuseDelegateHeaders(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	req := httptest.NewRequest(http.MethodGet, "/x", http.NoBody)
	req.Header.Set(DelegateTokenHeader, "")
	rec := httptest.NewRecorder()
	RefuseDelegateHeaders(true, ok).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("on: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	RefuseDelegateHeaders(false, ok).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("off: %d", rec.Code)
	}
}

func TestNewAskDelegation_Rules(t *testing.T) {
	v := &fakeAskVerifier{}
	for name, tok := range map[string]string{
		"short":           "short",
		"gateway shape":   gatewayTokenShape + strings.Repeat("x", 40),
		"admin token":     adminToken + strings.Repeat("y", 40),
		"aether-be token": delegateToken,
		"verify token":    askVerifyToken,
	} {
		admin := adminToken
		if name == "admin token" {
			admin = tok
		}
		if _, err := NewAskDelegation(tok, admin, delegateToken, askVerifyToken, v); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := NewAskDelegation(askToken, adminToken, delegateToken, askVerifyToken, nil); err == nil {
		t.Error("no verifier: accepted")
	}
}

// The verifier's wire contract: what it sends, and how it reads answers.
func TestDashboardAskVerifier_Wire(t *testing.T) {
	var got AskReadRequest
	var auth string
	status, answer := http.StatusOK, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != askVerifyPath {
			t.Errorf("path %s", r.URL.Path)
		}
		auth = r.Header.Get("Internal-Auth")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	v, err := NewDashboardAskVerifier(srv.URL, "vt")
	if err != nil {
		t.Fatal(err)
	}
	in := AskReadRequest{TenantID: askTenantA, UserSub: userA, ServerID: srvPlat, ConnectionID: askConnA, Tool: askReadTool,
		Arguments: json.RawMessage(`{"sql":"select 1"}`)}

	// A grant without the credential generation is not an answer.
	answer = `{"tenant_id":"` + askTenantA + `","user_sub":"` + userA + `","connection_id":"` + askConnA + `"}`
	if _, err := v.VerifyRead(context.Background(), &in); err == nil {
		t.Fatal("grant without connection_version accepted")
	}
	answer = `{"tenant_id":"` + strings.ToUpper(askTenantA) + `","user_sub":"` + userA + `","connection_id":"` + askConnA + `","connection_version":"3"}`
	g, err := v.VerifyRead(context.Background(), &in)
	if err != nil || g.TenantID != askTenantA || auth != "vt" || got.Tool != askReadTool || string(got.Arguments) != `{"sql":"select 1"}` {
		t.Fatalf("grant %+v err %v auth %q sent %+v", g, err, auth, got)
	}
	// An answer about another connection is not an answer.
	answer = `{"tenant_id":"` + askTenantA + `","user_sub":"` + userA + `","connection_id":"` + askConnB + `"}`
	if _, err := v.VerifyRead(context.Background(), &in); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("echo mismatch: %v", err)
	}
	status, answer = http.StatusNotFound, `{"error":{"code":"connection_not_found"}}`
	_, err = v.VerifyRead(context.Background(), &in)
	var ref *DelegationRefusal
	if err == nil || !errors.As(err, &ref) || ref.Code != "connection_not_found" {
		t.Fatalf("404: %v", err)
	}
	status, answer = http.StatusInternalServerError, ``
	if _, err := v.VerifyRead(context.Background(), &in); err == nil || errors.As(err, &ref) {
		t.Fatalf("500 must be unavailable, got %v", err)
	}
}
