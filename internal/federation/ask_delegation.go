package federation

// The Ask read credential (Plan #23 B9).
//
// aiqg-dashboard-be's Ask may read evidence from a customer's own systems
// through this proxy. It holds a second delegate credential,
// MCP_ASK_DELEGATE_TOKEN, distinct from aether-be's MCP_DELEGATE_TOKEN, sent in
// the same TAS-MCP-Delegate-Token header but accepted only on its own listener
// (MCP_ASK_DELEGATION_PORT, default 8087), whose NetworkPolicy admits
// aiqg-dashboard-be pods only. Each credential is refused on the other's
// listener (the hashes differ), and both are refused on the main listener.
//
// It is narrower than aether-be's:
//
//   - tools/call only (no tools/list), on POST /api/v1/federation/servers/{id}/invoke;
//   - it names a tenant directly, the acting user, and the stored connection
//     it means to read, all three required:
//
//     TAS-MCP-On-Behalf-Of-Tenant:    the AIQG tenant uuid
//     TAS-MCP-On-Behalf-Of-User:      the asking user's Keycloak sub
//     TAS-MCP-Expected-Connection-Id: the connection the read is bound to
//
//     An Aether org header is a 400: this credential never acts for an org.
//   - every call is verified with aiqg-dashboard-be (POST
//     /internal/mcp/ask/verify, the same MCP_DELEGATION_VERIFY_TOKEN) with the
//     server, the tool and the arguments: the user must be an org-level member
//     of the tenant, the connection must be that tenant's live connection for
//     that server with "Ask may read this" switched on, and the tool and its
//     arguments must be on the read-only allowlist. So consent and the
//     allowlist are enforced here too, not only by the Ask loop that chose the
//     call.
//   - answers are never cached: a consent switched off takes effect on the
//     next call.
//
// After verification the call is attributed to the tenant (Result
// ask_delegated) and gets every tenant rule a TAS-Auth caller gets:
// visibility, allowed_tools, the expected-connection 409, connection
// injection, SEC-38 and the suspended refusal, and the boundary scan.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.uber.org/zap"

	"github.com/tributary-ai-services/tas-mcp/internal/identity"
)

// askVerifyPath is appended to AIQG_DASHBOARD_URL.
const askVerifyPath = "/internal/mcp/ask/verify"

// maxAskVerifyArgs bounds the arguments sent to verify (and so accepted).
const maxAskVerifyArgs = 16 << 10

// AskReadRequest is what the proxy asks aiqg-dashboard-be about one read.
type AskReadRequest struct {
	TenantID     string          `json:"tenant_id"`
	UserSub      string          `json:"user_sub"`
	ServerID     string          `json:"server_id"`
	ConnectionID string          `json:"connection_id"`
	Tool         string          `json:"tool"`
	Arguments    json.RawMessage `json:"arguments"`
}

// AskReadGrant is a verified read.
type AskReadGrant struct {
	TenantID     string `json:"tenant_id"`
	UserSub      string `json:"user_sub"`
	ConnectionID string `json:"connection_id"`
	// ConnectionVersion is the credential generation the dashboard checked
	// (secret_version). The proxy refuses (409) when the credential it would
	// inject is another generation: a rotation between verify and resolve
	// (the resolver caches for up to 60 s) must not read with credentials
	// nobody consented to.
	ConnectionVersion string `json:"connection_version"`
	Suspended         bool   `json:"suspended"`
}

// AskVerifier answers whether one read may run.
type AskVerifier interface {
	VerifyRead(ctx context.Context, req *AskReadRequest) (*AskReadGrant, error)
}

// AskDelegation is the Ask read credential. Nil on HTTPHandlers = off.
type AskDelegation struct {
	tokenSum [sha256.Size]byte
	Name     string
	Verifier AskVerifier
}

// NewAskDelegation validates the configuration: the token rules of
// NewDelegation, and it must differ from aether-be's delegate token.
func NewAskDelegation(token, adminToken, otherDelegateToken, verifyToken string, v AskVerifier) (*AskDelegation, error) {
	switch {
	case v == nil:
		return nil, errors.New("ask delegation: no verifier (AIQG_DASHBOARD_URL and MCP_DELEGATION_VERIFY_TOKEN)")
	case len(token) < minDelegateTokenLen:
		return nil, fmt.Errorf("ask delegation: MCP_ASK_DELEGATE_TOKEN must be at least %d characters", minDelegateTokenLen)
	case strings.HasPrefix(token, gatewayTokenShape):
		return nil, errors.New("ask delegation: MCP_ASK_DELEGATE_TOKEN must not look like a gateway token (tas_qg_live_)")
	case adminToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(adminToken)) == 1:
		return nil, errors.New("ask delegation: MCP_ASK_DELEGATE_TOKEN must differ from MCP_ADMIN_TOKEN")
	case otherDelegateToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(otherDelegateToken)) == 1:
		return nil, errors.New("ask delegation: MCP_ASK_DELEGATE_TOKEN must differ from MCP_DELEGATE_TOKEN")
	case verifyToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(verifyToken)) == 1:
		return nil, errors.New("ask delegation: MCP_ASK_DELEGATE_TOKEN must differ from MCP_DELEGATION_VERIFY_TOKEN")
	}
	return &AskDelegation{tokenSum: sha256.Sum256([]byte(token)), Name: AskDelegateName, Verifier: v}, nil
}

// AskDelegateName is recorded on tool-call events as delegated_by.
const AskDelegateName = "aiqg-ask"

// Matches reports, in constant time on hashes, whether presented is the token.
func (d *AskDelegation) Matches(presented string) bool {
	if d == nil || presented == "" {
		return false
	}
	sum := sha256.Sum256([]byte(presented))
	return subtle.ConstantTimeCompare(sum[:], d.tokenSum[:]) == 1
}

// RefuseDelegateHeaders wraps the main listener: when any delegate credential
// is on, a request that carries the header is refused on every route.
func RefuseDelegateHeaders(on bool, next http.Handler) http.Handler {
	if !on {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if HasDelegateHeader(r) {
			delegationOutcomes.WithLabelValues("wrong_listener").Inc()
			http.Error(w, "the delegate credential is accepted only on the delegated listener", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- AIQG verifier ----------------------------------------------------------

// DashboardAskVerifier calls aiqg-dashboard-be.
type DashboardAskVerifier struct {
	HTTP    *http.Client
	BaseURL string
	Token   string
}

// NewDashboardAskVerifier builds the verifier.
func NewDashboardAskVerifier(baseURL, token string) (*DashboardAskVerifier, error) {
	if baseURL == "" || token == "" {
		return nil, errors.New("ask verifier needs AIQG_DASHBOARD_URL and MCP_DELEGATION_VERIFY_TOKEN")
	}
	return &DashboardAskVerifier{HTTP: &http.Client{Timeout: DefaultDelegationTimeout, CheckRedirect: refuseRedirect},
		BaseURL: strings.TrimRight(baseURL, "/"), Token: token}, nil
}

// VerifyRead implements AskVerifier. 200 is a grant that must echo the
// tenant, user and connection asked about; 403 or 404 a refusal; anything
// else unavailable.
func (v *DashboardAskVerifier) VerifyRead(ctx context.Context, in *AskReadRequest) (*AskReadGrant, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDelegationUnavailable, err)
	}
	// #nosec G704 -- BaseURL is operator config (AIQG_DASHBOARD_URL), not caller input
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.BaseURL+askVerifyPath, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDelegationUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Internal-Auth", v.Token)
	resp, err := v.HTTP.Do(req) // #nosec G704 -- see above
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDelegationUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxDelegationAnswer))

	switch resp.StatusCode {
	case http.StatusOK:
		var g AskReadGrant
		if err := json.Unmarshal(raw, &g); err != nil || !strings.EqualFold(g.TenantID, in.TenantID) ||
			g.UserSub != in.UserSub || g.ConnectionID != in.ConnectionID || g.ConnectionVersion == "" {
			return nil, fmt.Errorf("%w: malformed ask verify answer", ErrDelegationUnavailable)
		}
		g.TenantID = strings.ToLower(g.TenantID)
		return &g, nil
	case http.StatusForbidden, http.StatusNotFound:
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		code := e.Error.Code
		if code == "" {
			code = refusalUnspecified
		}
		return nil, &DelegationRefusal{Code: code}
	default:
		return nil, fmt.Errorf("%w: ask verify answered %d", ErrDelegationUnavailable, resp.StatusCode)
	}
}

// ---- the listener -------------------------------------------------------------

// SetAskDelegation installs the Ask read credential. Nil turns it off.
func (h *HTTPHandlers) SetAskDelegation(d *AskDelegation) {
	h.askDelegation = d
}

// AskHandler is the Ask listener's whole HTTP surface
// (MCP_ASK_DELEGATION_PORT): POST /api/v1/federation/servers/{id}/invoke with
// the Ask credential, tools/call only. Nil when it is off.
func (h *HTTPHandlers) AskHandler() http.Handler {
	if h.askDelegation == nil {
		return nil
	}
	r := mux.NewRouter()
	r.HandleFunc("/api/v1/federation/servers/{id}/invoke", func(w http.ResponseWriter, req *http.Request) {
		h.serveInvoke(w, req, h.askIdentity)
	}).Methods(http.MethodPost)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !HasDelegateHeader(req) {
			askOutcomes.WithLabelValues("not_delegated").Inc()
			http.Error(w, "this listener serves Ask reads only", http.StatusForbidden)
			return
		}
		r.ServeHTTP(w, req)
	})
}

// askIdentity authenticates an Ask read and verifies it with
// aiqg-dashboard-be. A bad credential or a refusal is a 403, an unanswerable
// verify a 503; in neither case is a connection resolved or a server reached.
func (h *HTTPHandlers) askIdentity(w http.ResponseWriter, r *http.Request, call *MCPRequest) (context.Context, bool) {
	d := h.askDelegation
	if d == nil {
		http.Error(w, "Ask reads are off", http.StatusForbidden)
		return nil, false
	}
	if headerPresent(r, "TAS-Auth") || headerPresent(r, AdminTokenHeader) || headerPresent(r, OnBehalfOfOrgHeader) {
		askOutcomes.WithLabelValues("ambiguous").Inc()
		http.Error(w, "send the Ask credential alone, without TAS-Auth, an admin token or an org", http.StatusBadRequest)
		return nil, false
	}
	tok, one := singleHeader(r, DelegateTokenHeader)
	if !one {
		askOutcomes.WithLabelValues("ambiguous").Inc()
		http.Error(w, "send exactly one "+DelegateTokenHeader, http.StatusBadRequest)
		return nil, false
	}
	if !d.Matches(tok) {
		askOutcomes.WithLabelValues("bad_token").Inc()
		h.logger.Warn("federation: Ask read refused: invalid credential", zap.String("path", r.URL.Path))
		http.Error(w, "invalid "+DelegateTokenHeader, http.StatusForbidden)
		return nil, false
	}
	in, status, msg := askReadRequest(r, call)
	if status != 0 {
		http.Error(w, msg, status)
		return nil, false
	}
	tenant, user, tool, serverID := in.TenantID, in.UserSub, in.Tool, in.ServerID
	g, err := d.Verifier.VerifyRead(r.Context(), in)
	switch {
	case err == nil && g != nil:
	case errors.Is(err, ErrDelegationRefused):
		askOutcomes.WithLabelValues("refused").Inc()
		code := refusalUnspecified
		var ref *DelegationRefusal
		if errors.As(err, &ref) {
			code = ref.Code
		}
		h.logger.Warn("federation: Ask read refused", zap.String("tenant_id", tenant), zap.String("server_id", serverID),
			zap.String("tool", tool), zap.String("user_sub_hash", SubHash(user)), zap.String("code", code))
		http.Error(w, "Ask read refused: "+code, http.StatusForbidden)
		return nil, false
	default:
		askOutcomes.WithLabelValues("unavailable").Inc()
		h.logger.Warn("federation: Ask read refused: verify unavailable", zap.Error(err))
		http.Error(w, "Ask read could not be verified; retry", http.StatusServiceUnavailable)
		return nil, false
	}
	askOutcomes.WithLabelValues("verified").Inc()
	return identity.WithIdentity(r.Context(), &identity.Identity{
		Attributed:           true,
		Result:               identity.ResultAskDelegated,
		TenantID:             g.TenantID,
		Suspended:            g.Suspended,
		UserID:               g.UserSub,
		DelegatedBy:          d.Name,
		ExpectedConnectionID: g.ConnectionID,
		// The generation verify checked; see AskReadGrant.ConnectionVersion.
		ExpectedConnectionVersion: g.ConnectionVersion,
		SourceApp:                 d.Name,
		ToolCallID:                clipHeader(r.Header.Get("TAS-Tool-Call-Id")),
		AgentID:                   clipHeader(r.Header.Get("TAS-Agent-Id")),
	}), true
}

// askReadRequest reads the three names, the method and the call of an Ask
// read. A non-zero status is the refusal to write (and its outcome counted).
func askReadRequest(r *http.Request, call *MCPRequest) (in *AskReadRequest, status int, msg string) {
	tenant, okT := singleHeader(r, OnBehalfOfTenantHeader)
	user, okU := singleHeader(r, OnBehalfOfUserHeader)
	conn, okC := singleHeader(r, ExpectedConnectionHeader)
	tenant = strings.ToLower(tenant)
	if !okT || !okU || !okC || !isUUID(tenant) || !ValidDelegateID(user) || !isUUID(conn) {
		askOutcomes.WithLabelValues("bad_headers").Inc()
		return nil, http.StatusBadRequest, "an Ask read needs exactly one UUID in " + OnBehalfOfTenantHeader +
			", one " + OnBehalfOfUserHeader + " and one UUID in " + ExpectedConnectionHeader
	}
	if call.Method != methodToolsCall {
		askOutcomes.WithLabelValues("wrong_method").Inc()
		return nil, http.StatusForbidden, "the Ask credential may only run tools/call"
	}
	tool, _ := call.Params["name"].(string)
	args, err := json.Marshal(call.Params["arguments"])
	if strings.TrimSpace(tool) == "" || err != nil || len(args) > maxAskVerifyArgs {
		askOutcomes.WithLabelValues("bad_call").Inc()
		return nil, http.StatusBadRequest, "an Ask read needs a tool name and at most 16 KiB of arguments"
	}
	return &AskReadRequest{TenantID: tenant, UserSub: user, ServerID: mux.Vars(r)["id"],
		ConnectionID: strings.ToLower(conn), Tool: tool, Arguments: args}, 0, ""
}

// askOutcomes counts Ask-read decisions, by outcome: a closed set (verified,
// bad_token, ambiguous, bad_headers, bad_call, refused, unavailable,
// wrong_method, not_delegated).
var askOutcomes = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: "tas_mcp",
	Name:      "ask_read_decisions_total",
	Help:      "Ask read credential decisions at the MCP proxy (Plan #23 B9), by outcome.",
}, []string{"outcome"})

// DefaultAskDelegationTimeout bounds one verify call.
const DefaultAskDelegationTimeout = 2 * time.Second
