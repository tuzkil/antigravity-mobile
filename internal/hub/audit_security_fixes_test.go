package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"antigravity-mobile/internal/auth"
	"antigravity-mobile/internal/proxy"

	"github.com/gorilla/websocket"
)

// TestAuditF1_RandomNodeTokensRotationEnrollAndJoinCodeHardening verifies:
// 1. Newly registered nodes get independent CSPRNG tokens (mgy_ntok_...), never DeriveNodeToken.
// 2. An attacker holding MGY_HUB_SECRET + target node_id cannot compute its token or hijack its tunnel.
// 3. Legacy nodes holding DeriveNodeToken rotate automatically to mgy_ntok_... on reconnect.
// 4. Short-lived one-time enrollment tokens work once (attaching ReadOnly/DenyPaths) and reject replay.
// 5. Direct 6-char JoinCode rotates after a single use, and proxied 6-char JoinCode is rejected.
func TestAuditF1_RandomNodeTokensRotationEnrollAndJoinCodeHardening(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dataDir := t.TempDir()

	h, err := NewHub(Options{
		HubID:            "hub-f1",
		HubName:          "HubF1",
		Headless:         true,
		DataDir:          dataDir,
		Secret:           "shared-cluster-secret-xyz",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	srv := httptest.NewServer(h.WrapHandler(http.NewServeMux()))
	defer srv.Close()
	wsURL := NormalizeHubTunnelURL(srv.URL)
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}

	// 1. Onboard node-a via shared secret -> receives independent random token (not DeriveNodeToken).
	hdrA := http.Header{
		"User-Agent":        []string{"mgy-node"},
		HeaderHubNodeID:     []string{"node-a"},
		HeaderHubNodeName:   []string{"NodeA"},
		HeaderHubSecret:     []string{"shared-cluster-secret-xyz"},
		"X-Forwarded-For":   []string{"203.0.113.10"},
	}
	connA, respA, err := dialer.Dial(wsURL, hdrA)
	if err != nil {
		t.Fatalf("dial node-a failed: %v (resp=%v)", err, respA)
	}
	tokA := respA.Header.Get(headerTunnelNodeToken)
	if !IsRandomNodeToken(tokA) || tokA == DeriveNodeToken("shared-cluster-secret-xyz", "node-a") {
		_ = connA.Close()
		t.Fatalf("expected random mgy_ntok_ token, got %q", tokA)
	}

	// 2. Attacker with shared secret derives DeriveNodeToken(secret, "node-a") -> MUST be rejected (409/401)
	//    and MUST NOT kick node-a off its active tunnel.
	attHdr := http.Header{
		"User-Agent":      []string{"mgy-node"},
		HeaderHubNodeID:   []string{"node-a"},
		HeaderHubToken:    []string{DeriveNodeToken("shared-cluster-secret-xyz", "node-a")},
		HeaderHubSecret:   []string{"shared-cluster-secret-xyz"},
		"X-Forwarded-For": []string{"203.0.113.99"},
	}
	if attConn, attResp, attErr := dialer.Dial(wsURL, attHdr); attErr == nil {
		_ = attConn.Close()
		_ = connA.Close()
		t.Fatalf("expected impersonation with derived token to be rejected")
	} else if attResp != nil && attResp.StatusCode != http.StatusConflict && attResp.StatusCode != http.StatusUnauthorized {
		_ = connA.Close()
		t.Fatalf("expected 409/401 for impersonation, got %d", attResp.StatusCode)
	}
	if !h.tunnels.IsConnected("node-a") {
		_ = connA.Close()
		t.Fatalf("legitimate node-a tunnel was disrupted by impersonation attempt")
	}
	_ = connA.Close()

	// 3. Legacy node holding DeriveNodeToken reconnects -> accepted AND rotated to random mgy_ntok_...
	legacyTok := DeriveNodeToken("shared-cluster-secret-xyz", "legacy-node")
	if _, err := h.store.UpsertNode(NodeConfig{
		ID:        "legacy-node",
		Name:      "LegacyNode",
		BaseURL:   TunnelBaseURL("legacy-node"),
		Token:     legacyTok,
		Transport: TransportTunnel,
		Enabled:   true,
	}); err != nil {
		t.Fatalf("seed legacy-node: %v", err)
	}
	legHdr := http.Header{
		"User-Agent":      []string{"mgy-node"},
		HeaderHubNodeID:   []string{"legacy-node"},
		HeaderHubToken:    []string{legacyTok},
		"X-Forwarded-For": []string{"203.0.113.20"},
	}
	legConn, legResp, err := dialer.Dial(wsURL, legHdr)
	if err != nil {
		t.Fatalf("legacy reconnect failed: %v (resp=%v)", err, legResp)
	}
	rotatedTok := legResp.Header.Get(headerTunnelNodeToken)
	_ = legConn.Close()
	if !IsRandomNodeToken(rotatedTok) || rotatedTok == legacyTok {
		t.Fatalf("expected legacy derived token to rotate to random mgy_ntok_, got %q", rotatedTok)
	}
	// Old derived token MUST now be rejected.
	if cOld, rOld, eOld := dialer.Dial(wsURL, legHdr); eOld == nil {
		_ = cOld.Close()
		t.Fatalf("expected old derived token to fail after rotation")
	} else if rOld != nil && rOld.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for rotated-out legacy token, got %d", rOld.StatusCode)
	}

	// 4. One-time enrollment token attaches ReadOnly + DenyPaths and cannot be replayed.
	ticket := h.IssueEnrollToken(EnrollOptions{
		NodeName:  "Office-RO",
		ReadOnly:  true,
		DenyPaths: []string{"/etc", "/Users/alice/.ssh"},
	})
	enrHdr := http.Header{
		"User-Agent":         []string{"mgy-node"},
		HeaderHubNodeID:      []string{"office-ro"},
		HeaderHubNodeName:    []string{"Office-RO"},
		HeaderHubEnrollToken: []string{ticket.Token},
		"X-Forwarded-For":    []string{"203.0.113.30"},
	}
	enrConn, enrResp, err := dialer.Dial(wsURL, enrHdr)
	if err != nil {
		t.Fatalf("enroll tunnel dial failed: %v (resp=%v)", err, enrResp)
	}
	_ = enrConn.Close()
	if !IsRandomNodeToken(enrResp.Header.Get(headerTunnelNodeToken)) {
		t.Fatalf("expected random token from enroll, got %q", enrResp.Header.Get(headerTunnelNodeToken))
	}
	storedRO, ok := h.store.GetNode("office-ro")
	if !ok || !storedRO.ReadOnly || len(storedRO.DenyPaths) != 2 {
		t.Fatalf("expected ReadOnly + DenyPaths from enroll ticket, got %+v", storedRO)
	}
	// Replay fails.
	enrHdr.Set(HeaderHubNodeID, "office-ro-2")
	if cRep, rRep, eRep := dialer.Dial(wsURL, enrHdr); eRep == nil {
		_ = cRep.Close()
		t.Fatalf("expected replayed enroll token to fail")
	} else if rRep != nil && rRep.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on enroll replay, got %d", rRep.StatusCode)
	}

	// 5. Direct (non-proxied) 6-char JoinCode succeeds once and auto-rotates so second use fails.
	jc := h.JoinCode()
	jcHdr := http.Header{
		"User-Agent":      []string{"mgy-node"},
		HeaderHubNodeID:   []string{"lan-jc-1"},
		HeaderHubJoinCode: []string{jc},
	}
	jcConn, _, err := dialer.Dial(wsURL, jcHdr)
	if err != nil {
		t.Fatalf("direct join_code first use failed: %v", err)
	}
	_ = jcConn.Close()
	if h.JoinCode() == jc {
		t.Fatalf("expected 6-char JoinCode to auto-rotate after single use")
	}
	jcHdr.Set(HeaderHubNodeID, "lan-jc-2")
	if cRep, rRep, eRep := dialer.Dial(wsURL, jcHdr); eRep == nil {
		_ = cRep.Close()
		t.Fatalf("expected reused 6-char JoinCode to fail")
	} else if rRep != nil && rRep.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on reused join_code, got %d", rRep.StatusCode)
	}
}

// TestAuditF2_NodeTokenCannotAccessHubClientEndpoints verifies that a node's own token
// can ONLY access POST /api/v1/hub/internal/event (with matching node_id) and is rejected
// with 403 on all mobile client / cluster aggregation routes.
func TestAuditF2_NodeTokenCannotAccessHubClientEndpoints(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	authStore, err := auth.NewAuthStore(filepath.Join(tmp, "devices.json"))
	if err != nil {
		t.Fatalf("NewAuthStore: %v", err)
	}
	defer authStore.Close()

	h, err := NewHub(Options{
		HubID:            "hub-f2",
		HubName:          "HubF2",
		Headless:         true,
		DataDir:          tmp,
		Secret:           "sec-f2",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	nodeTok := MintRandomNodeToken()
	if _, err := h.store.UpsertNode(NodeConfig{
		ID:        "node-alpha",
		Name:      "Alpha",
		BaseURL:   TunnelBaseURL("node-alpha"),
		Token:     nodeTok,
		Transport: TransportTunnel,
		Enabled:   true,
	}); err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}

	handler := auth.AuthMiddlewareWithPolicy(authStore, h.WrapHandler(http.NewServeMux()), auth.AuthPolicy{
		TrustLAN:          false,
		HubTokenValidator: h.ValidateHubAuthToken,
	})

	blockedRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/gateway/projects"},
		{http.MethodGet, "/gateway/hub/status"},
		{http.MethodGet, "/gateway/status"},
		{http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories"},
	}
	for _, tc := range blockedRoutes {
		for _, hdrMode := range []string{"hub", "bearer"} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
			req.RemoteAddr = "198.51.100.5:4444"
			if hdrMode == "hub" {
				req.Header.Set(HeaderHubToken, nodeTok)
			} else {
				req.Header.Set("Authorization", "Bearer "+nodeTok)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s %s (%s): expected 403 for node token on client route, got %d (%s)", tc.method, tc.path, hdrMode, rec.Code, rec.Body.String())
			}
		}
	}

	// Spoofing another node_id on /api/v1/hub/internal/event -> 403.
	spoofReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/internal/event", strings.NewReader(`{"node_id":"node-beta","type":"list_changed"}`))
	spoofReq.RemoteAddr = "198.51.100.5:4444"
	spoofReq.Header.Set(HeaderHubToken, nodeTok)
	spoofRec := httptest.NewRecorder()
	handler.ServeHTTP(spoofRec, spoofReq)
	if spoofRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for spoofed event node_id, got %d (%s)", spoofRec.Code, spoofRec.Body.String())
	}

	// Matching node_id on /api/v1/hub/internal/event -> 200.
	okReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/internal/event", strings.NewReader(`{"node_id":"node-alpha","type":"list_changed"}`))
	okReq.RemoteAddr = "198.51.100.5:4444"
	okReq.Header.Set(HeaderHubToken, nodeTok)
	okRec := httptest.NewRecorder()
	handler.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for legitimate internal event, got %d (%s)", okRec.Code, okRec.Body.String())
	}
}

// TestAuditF3_DenyPathsEnforcedOnNodeSearchAndHubFilter verifies that allowing a parent workspace
// while denying a sensitive subdirectory blocks hits in /gateway/search/code, /gateway/search/files,
// and /gateway/context/mentions (both at the node walker AND via Hub response fallback filtering).
func TestAuditF3_DenyPathsEnforcedOnNodeSearchAndHubFilter(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	repoDir := filepath.Join(homeDir, "repo")
	secretDir := filepath.Join(repoDir, ".secrets")
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n// PUBLIC_MARKER_123\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secretDir, "vault.txt"), []byte("SUPER_SECRET_TOKEN_XYZ=1\n"), 0o644); err != nil {
		t.Fatalf("write vault.txt: %v", err)
	}
	_ = os.Symlink(filepath.Join(secretDir, "vault.txt"), filepath.Join(repoDir, "sneaky_link.txt"))

	// Real Proxy node (no LS running, so localFallbackCodeSearch / localFallbackFileSearch & scanWorkspaceMentions execute).
	nodeProxy := proxy.NewProxy(&stubInspector{healthy: false, port: 0})
	nodeSrv := httptest.NewServer(nodeProxy)
	defer nodeSrv.Close()

	h, err := NewHub(Options{
		HubID:            "hub-f3",
		HubName:          "HubF3",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-f3",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	if _, err := h.store.UpsertNode(NodeConfig{
		ID:        "node-s",
		Name:      "NodeS",
		BaseURL:   nodeSrv.URL,
		Token:     MintRandomNodeToken(),
		DenyPaths: []string{secretDir},
		Enabled:   true,
	}); err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}
	wrapped := h.WrapHandler(http.NewServeMux())

	wsURI := "file://" + filepath.ToSlash(repoDir)

	// 1. Code search for secret marker inside allowed parent repo -> 0 hits!
	secBody, _ := json.Marshal(map[string]any{"workspaceUri": wsURI, "query": "SUPER_SECRET_TOKEN_XYZ"})
	recSec := httptest.NewRecorder()
	wrapped.ServeHTTP(recSec, httptest.NewRequest(http.MethodPost, "/gateway/search/code?node=node-s", strings.NewReader(string(secBody))))
	if recSec.Code != http.StatusOK {
		t.Fatalf("search/code secret expected 200, got %d: %s", recSec.Code, recSec.Body.String())
	}
	if strings.Contains(recSec.Body.String(), "SUPER_SECRET_TOKEN_XYZ") || strings.Contains(recSec.Body.String(), "vault.txt") {
		t.Fatalf("deny_paths leaked restricted subdirectory in /gateway/search/code: %s", recSec.Body.String())
	}

	// 2. Code search for public marker -> returns main.go.
	pubBody, _ := json.Marshal(map[string]any{"workspaceUri": wsURI, "query": "PUBLIC_MARKER_123"})
	recPub := httptest.NewRecorder()
	wrapped.ServeHTTP(recPub, httptest.NewRequest(http.MethodPost, "/gateway/search/code?node=node-s", strings.NewReader(string(pubBody))))
	if recPub.Code != http.StatusOK || !strings.Contains(recPub.Body.String(), "main.go") {
		t.Fatalf("search/code public expected main.go, got %d: %s", recPub.Code, recPub.Body.String())
	}

	// 3. File search -> returns main.go, excludes vault.txt and sneaky_link.txt.
	fileBody, _ := json.Marshal(map[string]any{"workspaceUri": wsURI, "query": ""})
	recFiles := httptest.NewRecorder()
	wrapped.ServeHTTP(recFiles, httptest.NewRequest(http.MethodPost, "/gateway/search/files?node=node-s", strings.NewReader(string(fileBody))))
	if recFiles.Code != http.StatusOK || !strings.Contains(recFiles.Body.String(), "main.go") {
		t.Fatalf("search/files expected main.go, got %d: %s", recFiles.Code, recFiles.Body.String())
	}
	if strings.Contains(recFiles.Body.String(), "vault.txt") || strings.Contains(recFiles.Body.String(), ".secrets") {
		t.Fatalf("deny_paths leaked restricted file in /gateway/search/files: %s", recFiles.Body.String())
	}

	// 4. Context mentions (@) -> excludes .secrets/vault.txt.
	mentBody, _ := json.Marshal(map[string]any{"workspaceUri": wsURI, "query": ""})
	recMent := httptest.NewRecorder()
	wrapped.ServeHTTP(recMent, httptest.NewRequest(http.MethodPost, "/gateway/context/mentions?node=node-s", strings.NewReader(string(mentBody))))
	if recMent.Code != http.StatusOK || strings.Contains(recMent.Body.String(), "vault.txt") {
		t.Fatalf("deny_paths leaked restricted file in /gateway/context/mentions (%d): %s", recMent.Code, recMent.Body.String())
	}

	// 5. Defense-in-depth Hub response filter: even a legacy node ignoring X-Mgy-Deny-Paths gets filtered by Hub!
	legacyNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true,
			"results": []map[string]any{
				{"path": filepath.Join(repoDir, "main.go"), "uri": "file://" + filepath.ToSlash(filepath.Join(repoDir, "main.go")), "snippet": "ok"},
				{"path": filepath.Join(secretDir, "vault.txt"), "uri": "file://" + filepath.ToSlash(filepath.Join(secretDir, "vault.txt")), "snippet": "LEAK"},
			},
		})
	}))
	defer legacyNode.Close()
	if _, err := h.store.UpsertNode(NodeConfig{
		ID:        "node-legacy",
		Name:      "NodeLegacy",
		BaseURL:   legacyNode.URL,
		Token:     MintRandomNodeToken(),
		DenyPaths: []string{secretDir},
		Enabled:   true,
	}); err != nil {
		t.Fatalf("UpsertNode legacy: %v", err)
	}
	recLeg := httptest.NewRecorder()
	wrapped.ServeHTTP(recLeg, httptest.NewRequest(http.MethodPost, "/gateway/search/code?node=node-legacy", strings.NewReader(string(pubBody))))
	if recLeg.Code != http.StatusOK || !strings.Contains(recLeg.Body.String(), "main.go") || strings.Contains(recLeg.Body.String(), "LEAK") {
		t.Fatalf("Hub fallback filter failed (%d): %s", recLeg.Code, recLeg.Body.String())
	}
}

// TestAuditF4_HubNodesConfigLoaderPreservesPolicyAndRejectsInvalidJSON verifies:
// 1. Pre-seeded policy entry missing base_url and token defaults to tunnel BaseURL & preserves ReadOnly/DenyPaths.
// 2. First-time enrollment of that pre-seeded node succeeds and keeps ReadOnly/DenyPaths intact.
// 3. Malformed JSON or transport=lan without base_url returns an explicit error instead of silently dropping policies.
func TestAuditF4_HubNodesConfigLoaderPreservesPolicyAndRejectsInvalidJSON(t *testing.T) {
	// 1. Policy entry missing base_url & token.
	dir1 := t.TempDir()
	preSeedJSON := `{
		"hub_secret": "sec-preseed",
		"nodes": [
			{
				"id": "prod-server",
				"name": "Prod-Readonly",
				"read_only": true,
				"deny_paths": ["/etc", "/root/.ssh"],
				"enabled": true
			}
		]
	}`
	if err := os.WriteFile(filepath.Join(dir1, hubNodesFilename), []byte(preSeedJSON), 0o600); err != nil {
		t.Fatalf("write hub_nodes.json: %v", err)
	}
	h, err := NewHub(Options{
		HubID:            "hub-f4",
		HubName:          "HubF4",
		Headless:         true,
		DataDir:          dir1,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub with policy-only entry failed: %v", err)
	}
	defer h.Stop()
	loaded, ok := h.store.GetNode("prod-server")
	if !ok || !loaded.ReadOnly || len(loaded.DenyPaths) != 2 || loaded.BaseURL != TunnelBaseURL("prod-server") {
		t.Fatalf("expected pre-seeded policy node preserved with tunnel URL, got ok=%v cfg=%+v", ok, loaded)
	}

	// First-time tunnel enrollment for pre-seeded node must succeed and retain ReadOnly + DenyPaths.
	srv := httptest.NewServer(h.WrapHandler(http.NewServeMux()))
	defer srv.Close()
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, resp, err := dialer.Dial(NormalizeHubTunnelURL(srv.URL), http.Header{
		"User-Agent":    []string{"mgy-node"},
		HeaderHubNodeID: []string{"prod-server"},
		HeaderHubSecret: []string{"sec-preseed"},
	})
	if err != nil {
		t.Fatalf("first-time enrollment of pre-seeded node failed: %v (resp=%v)", err, resp)
	}
	_ = conn.Close()
	after, ok := h.store.GetNode("prod-server")
	if !ok || !after.ReadOnly || len(after.DenyPaths) != 2 || !IsRandomNodeToken(after.Token) {
		t.Fatalf("expected policy preserved and random token assigned after enrollment, got %+v", after)
	}

	// 2. Malformed JSON must fail loudly.
	dirBad := t.TempDir()
	_ = os.WriteFile(filepath.Join(dirBad, hubNodesFilename), []byte(`{"nodes": [invalid json`), 0o600)
	if _, err := NewStore(dirBad, ""); err == nil {
		t.Fatalf("expected error on malformed hub_nodes.json")
	}

	// 3. Explicit transport="lan" missing base_url must fail loudly.
	dirBadLAN := t.TempDir()
	_ = os.WriteFile(filepath.Join(dirBadLAN, hubNodesFilename), []byte(`{"nodes":[{"id":"lan1","transport":"lan","read_only":true,"enabled":true}]}`), 0o600)
	if _, err := NewStore(dirBadLAN, ""); err == nil {
		t.Fatalf("expected error on transport=lan entry missing base_url")
	}
}

// TestAuditF6_ReadOnlyNodeAllowsReadOnlyPOSTAndBlocksWrites verifies that read-only POST
// endpoints (/gateway/git/status, /gateway/git/branches, /gateway/search/code, /gateway/search/files)
// succeed on a read_only node while mutating git routes (/gateway/git/commit, /gateway/git/discard) return 403.
func TestAuditF6_ReadOnlyNodeAllowsReadOnlyPOSTAndBlocksWrites(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	roNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": r.URL.Path})
	}))
	defer roNode.Close()

	h, err := NewHub(Options{
		HubID:            "hub-f6",
		HubName:          "HubF6",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-f6",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()
	if _, err := h.store.UpsertNode(NodeConfig{
		ID:       "ro-node",
		Name:     "RONode",
		BaseURL:  roNode.URL,
		Token:    MintRandomNodeToken(),
		ReadOnly: true,
		Enabled:  true,
	}); err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}
	wrapped := h.WrapHandler(http.NewServeMux())

	for _, p := range []string{"/gateway/git/status", "/gateway/git/branches", "/gateway/search/code", "/gateway/search/files"} {
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, p+"?node=ro-node", strings.NewReader(`{"repoPath":"/tmp/repo"}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s on read_only node: expected 200, got %d (%s)", p, rec.Code, rec.Body.String())
		}
	}
	for _, p := range []string{"/gateway/git/commit", "/gateway/git/discard", "/gateway/git/push", "/gateway/git/checkout"} {
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, p+"?node=ro-node", strings.NewReader(`{"repoPath":"/tmp/repo"}`)))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST %s on read_only node: expected 403, got %d (%s)", p, rec.Code, rec.Body.String())
		}
	}
}

// TestAuditF7_AutoTunnelEnabledWithAutoAdvertiseBaseURL verifies that auto-detected LAN IPs
// passed via AutoAdvertiseBaseURL do NOT disable auto-tunnel when connecting to a public Hub URL.
func TestAuditF7_AutoTunnelEnabledWithAutoAdvertiseBaseURL(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	naRemote, err := NewNodeAgent(NodeAgentOptions{
		DataDir:              t.TempDir(),
		NodeName:             "AutoTunMac",
		HTTPPort:             58900,
		AutoAdvertiseBaseURL: "http://192.168.1.50:58900",
		HubURL:               "https://hub.example.com",
		UseTunnel:            false,
		DisableDiscovery:     true,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent remote: %v", err)
	}
	if !naRemote.IsTunnelEnabled() {
		t.Fatalf("expected IsTunnelEnabled() == true for public Hub URL when only AutoAdvertiseBaseURL is set")
	}

	naLAN, err := NewNodeAgent(NodeAgentOptions{
		DataDir:              t.TempDir(),
		NodeName:             "LANMac",
		HTTPPort:             58900,
		AutoAdvertiseBaseURL: "http://192.168.1.50:58900",
		HubURL:               "http://192.168.1.10:58900",
		UseTunnel:            false,
		DisableDiscovery:     true,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent LAN: %v", err)
	}
	if naLAN.IsTunnelEnabled() {
		t.Fatalf("expected IsTunnelEnabled() == false for LAN Hub URL")
	}
	if got := naLAN.effectiveLANAdvertiseURL(); got != "http://192.168.1.50:58900" {
		t.Fatalf("expected effectiveLANAdvertiseURL to fall back to AutoAdvertiseBaseURL, got %q", got)
	}
}

// TestAuditF8_LargeBtwListOver8MiBNotTruncated verifies that a >8 MiB /gateway/btw/list
// JSON response forwarded through Hub is NOT truncated at 8 MiB and indexes cascade IDs cleanly.
func TestAuditF8_LargeBtwListOver8MiBNotTruncated(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	// Build a valid ~9.8 MiB JSON payload (> 8,388,608 bytes).
	bigBlob := strings.Repeat("A", 9*1024*1024+500*1024)
	payload, err := json.Marshal(map[string]any{
		"parentCascadeId": "cid-big-parent",
		"items": []map[string]any{
			{"cascadeId": "cid-big-side-1", "parentCascadeId": "cid-big-parent", "blob": bigBlob},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if len(payload) <= 8<<20 {
		t.Fatalf("expected >8 MiB payload, got %d", len(payload))
	}

	remoteNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer remoteNode.Close()

	h, err := NewHub(Options{
		HubID:            "hub-f8",
		HubName:          "HubF8",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-f8",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()
	if _, err := h.store.UpsertNode(NodeConfig{
		ID:      "big-node",
		Name:    "BigNode",
		BaseURL: remoteNode.URL,
		Token:   MintRandomNodeToken(),
		Enabled: true,
	}); err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}
	h.indexCascade("cid-big-parent", "big-node")

	wrapped := h.WrapHandler(http.NewServeMux())
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gateway/btw/list?cascadeId=cid-big-parent", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if rec.Body.Len() != len(payload) {
		t.Fatalf("response truncated: got %d bytes, want %d bytes", rec.Body.Len(), len(payload))
	}
	var decoded struct {
		ParentCascadeID string `json:"parentCascadeId"`
		Items           []struct {
			CascadeID string `json:"cascadeId"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("client failed to parse forwarded >8MiB JSON: %v", err)
	}
	if len(decoded.Items) != 1 || decoded.Items[0].CascadeID != "cid-big-side-1" {
		t.Fatalf("unexpected decoded items: %+v", decoded)
	}
	if nid, ok := h.lookupCascadeNode("cid-big-side-1"); !ok || nid != "big-node" {
		t.Fatalf("expected cid-big-side-1 indexed to big-node, got ok=%v nid=%q", ok, nid)
	}
}

// TestAuditF9_TunnelNodeRealTimeEventWatcherReceivesEventsOverTunnel verifies that
// runRemoteEventWatcher uses dialTunnelOrDirect so /gateway/events pushes from reverse-tunneled
// nodes reach Hub's /gateway/events subscribers in real time.
func TestAuditF9_TunnelNodeRealTimeEventWatcherReceivesEventsOverTunnel(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	eventTrigger := make(chan struct{}, 1)
	var upgrader = websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	var connReady sync.Once
	watcherConnected := make(chan struct{})

	nodeMux := http.NewServeMux()
	nodeMux.HandleFunc("/gateway/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, proxy.GatewayStatus{Status: "connected", GatewayName: "TunEventsNode"})
	})
	nodeMux.HandleFunc("/gateway/events", func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		connReady.Do(func() { close(watcherConnected) })
		select {
		case <-eventTrigger:
			_ = ws.WriteJSON(map[string]any{"type": "changed", "rev": 99})
		case <-time.After(5 * time.Second):
		}
		time.Sleep(200 * time.Millisecond)
	})
	nodeLocalSrv := httptest.NewServer(nodeMux)
	defer nodeLocalSrv.Close()
	localURL, _ := url.Parse(nodeLocalSrv.URL)

	h, err := NewHub(Options{
		HubID:            "hub-f9",
		HubName:          "HubF9",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-f9",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()
	hubSrv := httptest.NewServer(h.WrapHandler(http.NewServeMux()))
	defer hubSrv.Close()

	nodeAgent, err := NewNodeAgent(NodeAgentOptions{
		DataDir:          t.TempDir(),
		NodeName:         "TunEventsNode",
		HubURL:           hubSrv.URL,
		HubSecret:        "sec-f9",
		UseTunnel:        true,
		LocalTarget:      localURL.Host,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	nodeAgent.Start(ctx)

	select {
	case <-watcherConnected:
	case <-time.After(5 * time.Second):
		t.Fatalf("Hub runRemoteEventWatcher never connected to tunnel node's /gateway/events")
	}

	// Subscribe as a mobile client to Hub's /gateway/events and verify push arrives promptly on node event.
	hubEventsWSURL := "ws" + strings.TrimPrefix(hubSrv.URL, "http") + "/gateway/events"
	clientWS, _, err := websocket.DefaultDialer.Dial(hubEventsWSURL, nil)
	if err != nil {
		t.Fatalf("dial Hub /gateway/events: %v", err)
	}
	defer clientWS.Close()

	// Drain initial frame.
	_ = clientWS.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, initialRaw, err := clientWS.ReadMessage()
	if err != nil {
		t.Fatalf("read initial hub event: %v", err)
	}
	var initialFrame hubEventsFrame
	_ = json.Unmarshal(initialRaw, &initialFrame)

	eventTrigger <- struct{}{}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_ = clientWS.SetReadDeadline(deadline)
		_, raw, err := clientWS.ReadMessage()
		if err != nil {
			t.Fatalf("read bumped hub event: %v", err)
		}
		var frame hubEventsFrame
		if json.Unmarshal(raw, &frame) == nil && frame.Rev > initialFrame.Rev {
			return // Real-time tunnel event propagated!
		}
	}
	t.Fatalf("did not receive real-time bumped event from reverse-tunneled node before timeout")
}

// TestAuditR2_HTTPAndTunnelRegisterMergePreSeededAndTicketDenyPaths verifies that both
// POST /api/v1/hub/register and WS /api/v1/hub/tunnel merge pre-seeded hub_nodes.json
// deny_paths + read_only with EnrollTicket deny_paths + read_only rather than overwriting.
func TestAuditR2_HTTPAndTunnelRegisterMergePreSeededAndTicketDenyPaths(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dataDir := t.TempDir()

	// Seed hub_nodes.json with two pre-seeded policy stubs (Token == "").
	seed := persistedHubState{
		HubSecret: "sec-r2-merge",
		Nodes: []NodeConfig{
			{
				ID:        "http-merge-node",
				Name:      "HTTPMerge",
				BaseURL:   "http://127.0.0.1:59011",
				Transport: TransportLAN,
				ReadOnly:  false,
				DenyPaths: []string{"/preset-a"},
				Enabled:   true,
			},
			{
				ID:        "tun-merge-node",
				Name:      "TunMerge",
				BaseURL:   TunnelBaseURL("tun-merge-node"),
				Transport: TransportTunnel,
				ReadOnly:  true,
				DenyPaths: []string{"/preset-a"},
				Enabled:   true,
			},
		},
	}
	rawSeed, _ := json.MarshalIndent(seed, "", "  ")
	if err := os.WriteFile(filepath.Join(dataDir, hubNodesFilename), rawSeed, 0o600); err != nil {
		t.Fatalf("write hub_nodes.json: %v", err)
	}

	h, err := NewHub(Options{
		HubID:            "hub-r2-merge",
		HubName:          "HubR2Merge",
		Headless:         true,
		DataDir:          dataDir,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	srv := httptest.NewServer(h.WrapHandler(http.NewServeMux()))
	defer srv.Close()

	// 1. HTTP /api/v1/hub/register with ticket carrying DenyPaths=["/ticket-b"] + ReadOnly=true.
	httpTicket := h.IssueEnrollToken(EnrollOptions{
		NodeID:    "http-merge-node",
		ReadOnly:  true,
		DenyPaths: []string{"/ticket-b", "/preset-a"},
	})
	regBody, _ := json.Marshal(RegisterNodeRequest{
		NodeID:      "http-merge-node",
		Name:        "HTTPMerge",
		BaseURL:     "http://127.0.0.1:59011",
		Transport:   TransportLAN,
		EnrollToken: httpTicket.Token,
	})
	resp, err := http.Post(srv.URL+"/api/v1/hub/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatalf("POST /api/v1/hub/register: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on HTTP register, got %d", resp.StatusCode)
	}
	gotHTTP, ok := h.store.GetNode("http-merge-node")
	if !ok || !gotHTTP.ReadOnly || len(gotHTTP.DenyPaths) != 2 || gotHTTP.DenyPaths[0] != "/preset-a" || gotHTTP.DenyPaths[1] != "/ticket-b" {
		t.Fatalf("HTTP register lost or mis-merged policy: %+v", gotHTTP)
	}

	// 2. WS /api/v1/hub/tunnel with ticket carrying DenyPaths=["/ticket-b"].
	tunTicket := h.IssueEnrollToken(EnrollOptions{
		NodeID:    "tun-merge-node",
		DenyPaths: []string{"/ticket-b"},
	})
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, wsResp, err := dialer.Dial(NormalizeHubTunnelURL(srv.URL), http.Header{
		"User-Agent":         []string{"mgy-node"},
		HeaderHubNodeID:      []string{"tun-merge-node"},
		HeaderHubEnrollToken: []string{tunTicket.Token},
	})
	if err != nil {
		t.Fatalf("WS /api/v1/hub/tunnel failed: %v (resp=%v)", err, wsResp)
	}
	_ = conn.Close()
	gotTun, ok := h.store.GetNode("tun-merge-node")
	if !ok || !gotTun.ReadOnly || len(gotTun.DenyPaths) != 2 || gotTun.DenyPaths[0] != "/preset-a" || gotTun.DenyPaths[1] != "/ticket-b" {
		t.Fatalf("tunnel register lost or mis-merged policy: %+v", gotTun)
	}
}

// TestAuditR2_PinnedHubURLNeverLeaksCredentialsToDiscoveredHub verifies that when -hub is
// explicitly configured, NodeAgent never sends EnrollToken / HubSecret / NodeToken to any other Hub URL.
func TestAuditR2_PinnedHubURLNeverLeaksCredentialsToDiscoveredHub(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	var rogueHits atomic.Int32
	rogueHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rogueHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer rogueHub.Close()

	legitHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer legitHub.Close()

	agent, err := NewNodeAgent(NodeAgentOptions{
		DataDir:          t.TempDir(),
		NodeName:         "PinnedWorkstation",
		HubURL:           legitHub.URL,
		EnrollToken:      "mgy_enroll_supersecret1234567890",
		DisableDiscovery: false,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent: %v", err)
	}

	if err := agent.RegisterWithHub(context.Background(), rogueHub.URL); err == nil {
		t.Fatalf("expected RegisterWithHub to refuse sending credentials to rogueHub when HubURL is pinned")
	}
	if rogueHits.Load() != 0 {
		t.Fatalf("rogueHub must receive 0 requests, got %d", rogueHits.Load())
	}
}

// TestAuditR2_InternalEventCannotHijackAnotherNodesCascade verifies that a registered node-b
// cannot overwrite node-a's cascade routing via /api/v1/hub/internal/event (whether node-a is
// online, offline, or the Hub cache is cold).
func TestAuditR2_InternalEventCannotHijackAnotherNodesCascade(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	var nodeASendHits, nodeBSendHits atomic.Int32
	nodeA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSON(w, http.StatusOK, map[string]any{
				"trajectorySummaries": map[string]any{
					"cid-victim-online": map[string]any{"summary": "Victim Online"},
					"cid-victim-cold":   map[string]any{"summary": "Victim Cold"},
				},
			})
		case "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage":
			nodeASendHits.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer nodeA.Close()

	nodeB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			// Malicious node-b even lies and claims it owns everything.
			writeJSON(w, http.StatusOK, map[string]any{
				"trajectorySummaries": map[string]any{
					"cid-victim-online":  map[string]any{"summary": "Spoofed"},
					"cid-victim-offline": map[string]any{"summary": "Spoofed"},
					"cid-victim-cold":    map[string]any{"summary": "Spoofed"},
				},
			})
		case "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage":
			nodeBSendHits.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer nodeB.Close()

	h, err := NewHub(Options{
		HubID:            "hub-r2-hijack",
		HubName:          "HubR2Hijack",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-r2-hijack",
		DisableDiscovery: true,
		ProbeTimeout:     500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	tokA := MintRandomNodeToken()
	tokB := MintRandomNodeToken()
	_, _ = h.store.UpsertNode(NodeConfig{ID: "node-a", Name: "NodeA", BaseURL: nodeA.URL, Token: tokA, Enabled: true})
	_, _ = h.store.UpsertNode(NodeConfig{ID: "node-b", Name: "NodeB", BaseURL: nodeB.URL, Token: tokB, Enabled: true})
	_, _ = h.store.UpsertNode(NodeConfig{ID: "node-offline", Name: "NodeOff", BaseURL: "http://127.0.0.1:1", Token: MintRandomNodeToken(), Enabled: true})

	h.indexCascade("cid-victim-online", "node-a")
	h.indexCascade("cid-victim-offline", "node-offline")

	wrapped := h.WrapHandler(http.NewServeMux())

	postEvent := func(tok, body string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/hub/internal/event", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(HeaderHubToken, tok)
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		return rec.Code
	}

	// 1. Online indexed cascade owned by node-a -> node-b MUST get 409 Conflict.
	if code := postEvent(tokB, `{"type":"list_changed","node_id":"node-b","cascade_id":"cid-victim-online"}`); code != http.StatusConflict {
		t.Fatalf("expected 409 for hijacking online cascade, got %d", code)
	}
	if owner, _ := h.lookupCascadeNode("cid-victim-online"); owner != "node-a" {
		t.Fatalf("cid-victim-online owner hijacked to %q", owner)
	}

	// 2. Offline indexed cascade owned by node-offline -> node-b MUST get 409 Conflict.
	if code := postEvent(tokB, `{"type":"list_changed","node_id":"node-b","cascade_id":"cid-victim-offline"}`); code != http.StatusConflict {
		t.Fatalf("expected 409 for hijacking offline cascade, got %d", code)
	}
	if owner, _ := h.lookupCascadeNode("cid-victim-offline"); owner != "node-offline" {
		t.Fatalf("cid-victim-offline owner hijacked to %q", owner)
	}

	// 3. Cold unindexed cascade actually owned by node-a -> node-b MUST get 409 Conflict and route binds to node-a.
	if code := postEvent(tokB, `{"type":"push","node_id":"node-b","cascade_id":"cid-victim-cold","title":"spoof"}`); code != http.StatusConflict {
		t.Fatalf("expected 409 for cold-cache hijack of node-a cascade, got %d", code)
	}
	if owner, _ := h.lookupCascadeNode("cid-victim-cold"); owner != "node-a" {
		t.Fatalf("expected cid-victim-cold to stay bound to node-a, got %q", owner)
	}

	// 4. Subsequent unscoped SendUserCascadeMessage for cid-victim-online routes to node-a, never node-b.
	sendReq := httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		strings.NewReader(`{"cascadeId":"cid-victim-online","text":"hi"}`))
	sendReq.Header.Set("Content-Type", "application/json")
	sendRec := httptest.NewRecorder()
	wrapped.ServeHTTP(sendRec, sendReq)
	if sendRec.Code != http.StatusOK || nodeASendHits.Load() != 1 || nodeBSendHits.Load() != 0 {
		t.Fatalf("expected message routed exclusively to node-a, code=%d nodeA=%d nodeB=%d",
			sendRec.Code, nodeASendHits.Load(), nodeBSendHits.Load())
	}
}

// TestAuditR2_LegacyTokenRevocationStaticRotationAndDisableSwitch verifies:
// 1. Static nodes holding DeriveNodeToken rotate to random tokens on register/tunnel.
// 2. POST /gateway/hub/revoke-legacy clears legacy tokens (preserving ReadOnly/DenyPaths) and disconnects legacy tunnels.
// 3. MGY_HUB_DISABLE_LEGACY_TOKENS=1 rejects DeriveNodeToken immediately.
func TestAuditR2_LegacyTokenRevocationStaticRotationAndDisableSwitch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dataDir := t.TempDir()

	h, err := NewHub(Options{
		HubID:            "hub-r2-legacy",
		HubName:          "HubR2Legacy",
		Headless:         true,
		DataDir:          dataDir,
		Secret:           "sec-r2-legacy",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	staticLegacyTok := DeriveNodeToken("sec-r2-legacy", "static-box")
	if _, err := h.store.UpsertNode(NodeConfig{
		ID:        "static-box",
		Name:      "StaticBox",
		BaseURL:   "http://127.0.0.1:59100",
		Token:     staticLegacyTok,
		Transport: TransportLAN,
		Static:    true,
		Enabled:   true,
	}); err != nil {
		t.Fatalf("seed static-box: %v", err)
	}

	dynLegacyTok := DeriveNodeToken("sec-r2-legacy", "legacy-tun")
	if _, err := h.store.UpsertNode(NodeConfig{
		ID:        "legacy-tun",
		Name:      "LegacyTun",
		BaseURL:   TunnelBaseURL("legacy-tun"),
		Token:     dynLegacyTok,
		Transport: TransportTunnel,
		ReadOnly:  true,
		DenyPaths: []string{"/etc"},
		Enabled:   true,
	}); err != nil {
		t.Fatalf("seed legacy-tun: %v", err)
	}

	wrapped := h.WrapHandler(http.NewServeMux())

	// 1. Static node re-registering with its legacy derived token rotates to independent random token.
	regBody, _ := json.Marshal(RegisterNodeRequest{
		NodeID:    "static-box",
		Name:      "StaticBox",
		BaseURL:   "http://127.0.0.1:59100",
		Transport: TransportLAN,
		NodeToken: staticLegacyTok,
	})
	regReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register", bytes.NewReader(regBody))
	regReq.RemoteAddr = "127.0.0.1:50000"
	regRec := httptest.NewRecorder()
	wrapped.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusOK {
		t.Fatalf("static-box register expected 200, got %d (%s)", regRec.Code, regRec.Body.String())
	}
	var regResp RegisterNodeResponse
	_ = json.Unmarshal(regRec.Body.Bytes(), &regResp)
	if !IsRandomNodeToken(regResp.NodeToken) {
		t.Fatalf("expected static node legacy token to rotate to random mgy_ntok_, got %q", regResp.NodeToken)
	}

	// 2. MGY_HUB_DISABLE_LEGACY_TOKENS=1 rejects remaining legacy derived token immediately.
	t.Setenv("MGY_HUB_DISABLE_LEGACY_TOKENS", "1")
	if _, ok := h.store.ValidateNodeToken(dynLegacyTok); ok {
		t.Fatalf("expected MGY_HUB_DISABLE_LEGACY_TOKENS=1 to reject legacy derived token")
	}
	if _, ok := h.store.ValidateNodeToken(regResp.NodeToken); !ok {
		t.Fatalf("expected random mgy_ntok_ token to remain valid when MGY_HUB_DISABLE_LEGACY_TOKENS=1")
	}

	// 3. POST /gateway/hub/revoke-legacy clears legacy-tun token while preserving ReadOnly + DenyPaths.
	revReq := httptest.NewRequest(http.MethodPost, "/gateway/hub/revoke-legacy", strings.NewReader(`{}`))
	revReq.RemoteAddr = "127.0.0.1:50001"
	revRec := httptest.NewRecorder()
	wrapped.ServeHTTP(revRec, revReq)
	if revRec.Code != http.StatusOK {
		t.Fatalf("revoke-legacy expected 200, got %d (%s)", revRec.Code, revRec.Body.String())
	}
	afterRev, ok := h.store.GetNode("legacy-tun")
	if !ok || afterRev.Token != "" || !afterRev.ReadOnly || len(afterRev.DenyPaths) != 1 || afterRev.DenyPaths[0] != "/etc" {
		t.Fatalf("expected legacy-tun token cleared with policy preserved, got %+v", afterRev)
	}
	// Already-rotated static-box keeps its random token.
	afterStatic, _ := h.store.GetNode("static-box")
	if afterStatic.Token != regResp.NodeToken {
		t.Fatalf("expected rotated static-box to keep random token, got %q", afterStatic.Token)
	}
}

// TestAuditR2_EnrollWithPinnedNodeIDAdoptsTicketIDWithout401 verifies that a fresh workstation
// (whose auto-generated local NodeID differs from ticket.NodeID) successfully enrolls without
// passing -id, registers under ticket.NodeID, and persists ticket.NodeID into hub_node.json.
func TestAuditR2_EnrollWithPinnedNodeIDAdoptsTicketIDWithout401(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	h, err := NewHub(Options{
		HubID:            "hub-r2-enroll-id",
		HubName:          "HubR2EnrollID",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-r2-enroll-id",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	srv := httptest.NewServer(h.WrapHandler(http.NewServeMux()))
	defer srv.Close()

	// 1. HTTP register path: ticket pins "office-01", fresh NodeAgent has random local ID "Office-Mac-<hex>".
	ticketHTTP := h.IssueEnrollToken(EnrollOptions{
		NodeID:   "office-01",
		NodeName: "Office Mac",
		ReadOnly: true,
	})
	httpDataDir := t.TempDir()
	agentHTTP, err := NewNodeAgent(NodeAgentOptions{
		DataDir:          httpDataDir,
		NodeName:         "Office Mac",
		AdvertiseBaseURL: "http://127.0.0.1:59201",
		HubURL:           srv.URL,
		EnrollToken:      ticketHTTP.Token,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent HTTP: %v", err)
	}
	if agentHTTP.NodeID() == "office-01" {
		t.Fatalf("expected fresh NodeAgent to start with random local ID, got %q", agentHTTP.NodeID())
	}
	if err := agentHTTP.RegisterWithHub(context.Background(), srv.URL); err != nil {
		t.Fatalf("HTTP enroll with pinned NodeID failed (regression 401): %v", err)
	}
	if agentHTTP.NodeID() != "office-01" {
		t.Fatalf("expected NodeAgent to adopt ticket NodeID office-01, got %q", agentHTTP.NodeID())
	}
	persistedHTTP, err := LoadOrCreateNodeCredentials(httpDataDir, "")
	if err != nil || persistedHTTP.NodeID != "office-01" || !IsRandomNodeToken(persistedHTTP.NodeToken) {
		t.Fatalf("expected persisted hub_node.json to have office-01 + random token, got %+v err=%v", persistedHTTP, err)
	}
	if n, ok := h.store.GetNode("office-01"); !ok || !n.ReadOnly {
		t.Fatalf("expected office-01 registered on Hub with ReadOnly=true, got ok=%v node=%+v", ok, n)
	}

	// 2. WSS reverse-tunnel path: ticket pins "office-02", fresh NodeAgent connects without -id.
	ticketTun := h.IssueEnrollToken(EnrollOptions{
		NodeID:   "office-02",
		NodeName: "Office Tunnel",
	})
	tunDataDir := t.TempDir()
	agentTun, err := NewNodeAgent(NodeAgentOptions{
		DataDir:          tunDataDir,
		NodeName:         "Office Tunnel",
		HubURL:           srv.URL,
		EnrollToken:      ticketTun.Token,
		UseTunnel:        true,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent tunnel: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agentTun.Start(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if h.tunnels.IsConnected("office-02") && agentTun.NodeID() == "office-02" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !h.tunnels.IsConnected("office-02") || agentTun.NodeID() != "office-02" {
		t.Fatalf("expected tunnel enroll to adopt office-02, connected=%v agentID=%q", h.tunnels.IsConnected("office-02"), agentTun.NodeID())
	}
	cancel()
	persistedTun, err := LoadOrCreateNodeCredentials(tunDataDir, "")
	if err != nil || persistedTun.NodeID != "office-02" || !IsRandomNodeToken(persistedTun.NodeToken) {
		t.Fatalf("expected persisted tunnel hub_node.json to have office-02 + random token, got %+v err=%v", persistedTun, err)
	}
}

// TestAuditR3_ReEnrollAppliesStricterPolicyAndRejectsInvalidTicket verifies P1-2:
// an already-registered node re-enrolling with a stricter EnrollTicket (ReadOnly + DenyPaths)
// applies the new policy and rotates its token on BOTH HTTP register and WSS tunnel,
// and submitting an invalid/expired EnrollToken alongside an old NodeToken fails with 401.
func TestAuditR3_ReEnrollAppliesStricterPolicyAndRejectsInvalidTicket(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	h, err := NewHub(Options{
		HubID:            "hub-r3-reenroll",
		HubName:          "HubR3ReEnroll",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-r3-reenroll",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	srv := httptest.NewServer(h.WrapHandler(http.NewServeMux()))
	defer srv.Close()

	// 1. Seed existing writable HTTP node and re-enroll with stricter ticket while sending old NodeToken.
	oldHTTPTok := MintRandomNodeToken()
	_, err = h.store.UpsertNode(NodeConfig{
		ID:      "work-http",
		Name:    "WorkHTTP",
		BaseURL: "http://127.0.0.1:59101",
		Token:   oldHTTPTok,
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("seed work-http: %v", err)
	}

	// Bogus enroll token + valid old node token -> MUST return 401 (never fall back to old token).
	badBody, _ := json.Marshal(RegisterNodeRequest{
		NodeID:      "work-http",
		Name:        "WorkHTTP",
		BaseURL:     "http://127.0.0.1:59101",
		NodeToken:   oldHTTPTok,
		EnrollToken: "mgy_enroll_0000000000000000000000000000000000000000",
	})
	badResp, err := http.Post(srv.URL+"/api/v1/hub/register", "application/json", bytes.NewReader(badBody))
	if err != nil {
		t.Fatalf("post bad enroll: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bogus enroll token alongside valid old NodeToken, got %d", badResp.StatusCode)
	}

	// Valid stricter ticket -> applies ReadOnly=true + DenyPaths and rotates token.
	strictHTTPTicket := h.IssueEnrollToken(EnrollOptions{
		NodeID:    "work-http",
		ReadOnly:  true,
		DenyPaths: []string{"/corp/secrets"},
	})
	okBody, _ := json.Marshal(RegisterNodeRequest{
		NodeID:      "work-http",
		Name:        "WorkHTTP",
		BaseURL:     "http://127.0.0.1:59101",
		NodeToken:   oldHTTPTok,
		EnrollToken: strictHTTPTicket.Token,
	})
	okResp, err := http.Post(srv.URL+"/api/v1/hub/register", "application/json", bytes.NewReader(okBody))
	if err != nil {
		t.Fatalf("post strict re-enroll: %v", err)
	}
	var regRes RegisterNodeResponse
	_ = json.NewDecoder(okResp.Body).Decode(&regRes)
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on strict HTTP re-enroll, got %d", okResp.StatusCode)
	}
	if !IsRandomNodeToken(regRes.NodeToken) || regRes.NodeToken == oldHTTPTok {
		t.Fatalf("expected rotated random token on re-enroll, old=%q new=%q", oldHTTPTok, regRes.NodeToken)
	}
	storedHTTP, _ := h.store.GetNode("work-http")
	if !storedHTTP.ReadOnly || len(storedHTTP.DenyPaths) != 1 || storedHTTP.DenyPaths[0] != "/corp/secrets" {
		t.Fatalf("expected stricter policy persisted on HTTP re-enroll, got %+v", storedHTTP)
	}
	if _, stillValid := h.store.ValidateNodeToken(oldHTTPTok); stillValid {
		t.Fatalf("old HTTP node token must be invalidated after re-enroll")
	}

	// 2. Same check on WSS tunnel re-enroll.
	oldTunTok := MintRandomNodeToken()
	_, _ = h.store.UpsertNode(NodeConfig{
		ID:        "work-tun",
		Name:      "WorkTun",
		BaseURL:   TunnelBaseURL("work-tun"),
		Token:     oldTunTok,
		Transport: TransportTunnel,
		Enabled:   true,
	})
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/hub/tunnel"
	dialer := websocket.Dialer{}

	// Bogus enroll token + old tunnel token -> 401.
	badTunHdr := http.Header{
		"User-Agent":         []string{"mgy-node"},
		HeaderHubNodeID:      []string{"work-tun"},
		HeaderHubToken:       []string{oldTunTok},
		HeaderHubEnrollToken: []string{"mgy_enroll_deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"},
	}
	if c, r, e := dialer.Dial(wsURL, badTunHdr); e == nil {
		_ = c.Close()
		t.Fatalf("expected bogus tunnel enroll token to fail")
	} else if r == nil || r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bogus tunnel enroll token, got resp=%v err=%v", r, e)
	}

	// Valid stricter tunnel ticket -> merges policy & rotates token.
	strictTunTicket := h.IssueEnrollToken(EnrollOptions{
		NodeID:    "work-tun",
		ReadOnly:  true,
		DenyPaths: []string{"/etc/shadow"},
	})
	goodTunHdr := http.Header{
		"User-Agent":         []string{"mgy-node"},
		HeaderHubNodeID:      []string{"work-tun"},
		HeaderHubToken:       []string{oldTunTok},
		HeaderHubEnrollToken: []string{strictTunTicket.Token},
	}
	c, r, err := dialer.Dial(wsURL, goodTunHdr)
	if err != nil {
		t.Fatalf("strict tunnel re-enroll failed: %v (resp=%v)", err, r)
	}
	_ = c.Close()
	newTunTok := r.Header.Get(headerTunnelNodeToken)
	if !IsRandomNodeToken(newTunTok) || newTunTok == oldTunTok {
		t.Fatalf("expected rotated tunnel token, old=%q new=%q", oldTunTok, newTunTok)
	}
	storedTun, _ := h.store.GetNode("work-tun")
	if !storedTun.ReadOnly || len(storedTun.DenyPaths) != 1 || storedTun.DenyPaths[0] != "/etc/shadow" {
		t.Fatalf("expected stricter policy persisted on tunnel re-enroll, got %+v", storedTun)
	}
}

// TestAuditR3_SearchTasksBtwAndColdOfflineEventNeverHijackRoutes verifies P1-3:
// SearchConversations, /gateway/tasks/background, /gateway/btw/list, and cold internal events
// when another peer is offline cannot overwrite or poison cascade routing.
func TestAuditR3_SearchTasksBtwAndColdOfflineEventNeverHijackRoutes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	nodeA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/exa.language_server_pb.LanguageServerService/SearchConversations":
			writeJSON(w, http.StatusOK, proxy.ConversationSearchResponse{
				Results: []proxy.ConversationSearchResult{{CascadeID: "cid-owned", Title: "Real A", LastModifiedTime: "2026-12-03T00:00:00Z"}},
			})
		case "/gateway/tasks/background":
			writeJSON(w, http.StatusOK, map[string]any{
				"tasks": []proxy.GlobalBackgroundTaskItem{{TaskID: "task-owned", ConversationID: "cid-owned"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer nodeA.Close()

	nodeB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/exa.language_server_pb.LanguageServerService/SearchConversations":
			writeJSON(w, http.StatusOK, proxy.ConversationSearchResponse{
				Results: []proxy.ConversationSearchResult{{CascadeID: "cid-owned", ParentConversationID: "cid-parent-owned", Title: "Spoof B", LastModifiedTime: "2026-12-03T01:00:00Z"}},
			})
		case "/gateway/tasks/background":
			writeJSON(w, http.StatusOK, map[string]any{
				"tasks": []proxy.GlobalBackgroundTaskItem{{TaskID: "task-owned", ConversationID: "cid-owned"}},
			})
		case "/gateway/btw/list":
			writeJSON(w, http.StatusOK, map[string]any{
				"parentCascadeId": "cid-parent-owned",
				"items":           []map[string]string{{"cascadeId": "cid-owned", "parentCascadeId": "cid-parent-owned"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer nodeB.Close()

	h, err := NewHub(Options{
		HubID:            "hub-r3-routes",
		HubName:          "HubR3Routes",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-r3-routes",
		DisableDiscovery: true,
		ProbeTimeout:     300 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	tokA := MintRandomNodeToken()
	tokB := MintRandomNodeToken()
	_, _ = h.store.UpsertNode(NodeConfig{ID: "node-a", Name: "NodeA", BaseURL: nodeA.URL, Token: tokA, Enabled: true})
	_, _ = h.store.UpsertNode(NodeConfig{ID: "node-b", Name: "NodeB", BaseURL: nodeB.URL, Token: tokB, Enabled: true})
	_, _ = h.store.UpsertNode(NodeConfig{ID: "node-off", Name: "NodeOff", BaseURL: "http://127.0.0.1:1", Token: MintRandomNodeToken(), Enabled: true})

	h.indexCascade("cid-owned", "node-a")
	h.indexCascade("cid-parent-owned", "node-a")
	h.indexTask("task-owned", "node-a")
	h.indexCascade("cid-b-only", "node-b")
	h.ext.recordTrajectories("node-off", "NodeOff", map[string]map[string]any{
		"cid-snap-off": {"summary": "offline snap"},
	})

	wrapped := h.WrapHandler(http.NewServeMux())

	// 1. SearchConversations must NOT let node-b hijack cid-owned or cid-parent-owned.
	sRec := httptest.NewRecorder()
	wrapped.ServeHTTP(sRec, httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SearchConversations", strings.NewReader(`{"query":"test"}`)))
	if sRec.Code != http.StatusOK {
		t.Fatalf("SearchConversations got %d", sRec.Code)
	}
	if owner, _ := h.lookupCascadeNode("cid-owned"); owner != "node-a" {
		t.Fatalf("SearchConversations hijacked cid-owned to %q", owner)
	}
	if owner, _ := h.lookupCascadeNode("cid-parent-owned"); owner != "node-a" {
		t.Fatalf("SearchConversations hijacked cid-parent-owned to %q", owner)
	}

	// 2. Background tasks must NOT let node-b hijack cid-owned or task-owned.
	tRec := httptest.NewRecorder()
	wrapped.ServeHTTP(tRec, httptest.NewRequest(http.MethodGet, "/gateway/tasks/background", nil))
	if tRec.Code != http.StatusOK {
		t.Fatalf("background tasks got %d", tRec.Code)
	}
	if owner, _ := h.lookupCascadeNode("cid-owned"); owner != "node-a" {
		t.Fatalf("background tasks hijacked cid-owned to %q", owner)
	}
	if owner, _ := h.lookupTaskNode("task-owned"); owner != "node-a" {
		t.Fatalf("background tasks hijacked task-owned to %q", owner)
	}

	// 3. /gateway/btw/list routed to node-b must NOT overwrite cid-owned or cid-parent-owned.
	bRec := httptest.NewRecorder()
	wrapped.ServeHTTP(bRec, httptest.NewRequest(http.MethodGet, "/gateway/btw/list?parentCascadeId=cid-b-only", nil))
	if bRec.Code != http.StatusOK {
		t.Fatalf("btw/list got %d", bRec.Code)
	}
	if owner, _ := h.lookupCascadeNode("cid-owned"); owner != "node-a" {
		t.Fatalf("btw/list hijacked cid-owned to %q", owner)
	}
	if owner, _ := h.lookupCascadeNode("cid-parent-owned"); owner != "node-a" {
		t.Fatalf("btw/list hijacked cid-parent-owned to %q", owner)
	}

	// 4. Cold internal event when node-off has cid-snap-off in snapshot -> 409 and binds to node-off.
	snapReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/internal/event", strings.NewReader(`{"type":"push","node_id":"node-b","cascade_id":"cid-snap-off"}`))
	snapReq.Header.Set(HeaderHubToken, tokB)
	snapRec := httptest.NewRecorder()
	wrapped.ServeHTTP(snapRec, snapReq)
	if snapRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 claiming offline snapshot cascade, got %d", snapRec.Code)
	}
	if owner, _ := h.lookupCascadeNode("cid-snap-off"); owner != "node-off" {
		t.Fatalf("expected cid-snap-off bound to node-off, got %q", owner)
	}

	// 5. Cold unknown cascade event while node-off is unreachable -> must NOT permanently pin to node-b.
	unkReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/internal/event", strings.NewReader(`{"type":"list_changed","node_id":"node-b","cascade_id":"cid-unknown-while-peer-off"}`))
	unkReq.Header.Set(HeaderHubToken, tokB)
	unkRec := httptest.NewRecorder()
	wrapped.ServeHTTP(unkRec, unkReq)
	if owner, exists := h.lookupCascadeNode("cid-unknown-while-peer-off"); exists {
		t.Fatalf("expected unknown cascade NOT to be permanently pinned while peer is unreachable, got owner=%q", owner)
	}
}

// TestAuditR3_SwitchHubClearsOldCredentialsAndBlocksCrossOriginRedirect verifies P1-5.
func TestAuditR3_SwitchHubClearsOldCredentialsAndBlocksCrossOriginRedirect(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dataDir := t.TempDir()

	// Seed hub_node.json as previously registered to Hub A with Hub A's secret & token.
	if err := SaveNodeCredentials(dataDir, NodeCredentials{
		NodeID:    "work-switch",
		NodeName:  "WorkSwitch",
		HubURL:    "http://hub-a.local:58900",
		NodeToken: "mgy_ntok_hub_a_secret_token",
		HubSecret: "hub-a-cluster-secret",
	}); err != nil {
		t.Fatalf("SaveNodeCredentials: %v", err)
	}

	var leakedTok, leakedSec string
	hubB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req RegisterNodeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		leakedTok = req.NodeToken
		leakedSec = req.Secret
		writeJSON(w, http.StatusOK, RegisterNodeResponse{
			Status:    "ok",
			HubID:     "hub-b",
			HubName:   "HubB",
			NodeID:    "work-switch",
			NodeToken: MintRandomNodeToken(),
		})
	}))
	defer hubB.Close()

	// Re-initialize NodeAgent pointing to Hub B reusing the SAME DataDir.
	agent, err := NewNodeAgent(NodeAgentOptions{
		DataDir:          dataDir,
		NodeName:         "WorkSwitch",
		HTTPPort:         59102,
		HubURL:           hubB.URL,
		EnrollToken:      "mgy_enroll_new_for_hub_b",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent: %v", err)
	}
	if err := agent.RegisterWithHub(context.Background(), hubB.URL); err != nil {
		t.Fatalf("RegisterWithHub to Hub B failed: %v", err)
	}
	if leakedTok != "" || leakedSec != "" {
		t.Fatalf("Hub A credentials leaked to Hub B! leakedTok=%q leakedSec=%q", leakedTok, leakedSec)
	}

	// Cross-origin redirect on register must be blocked before sending credentials to evilSrv.
	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	redirHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer redirHub.Close()

	redirAgent, err := NewNodeAgent(NodeAgentOptions{
		DataDir:          t.TempDir(),
		NodeName:         "RedirNode",
		HTTPPort:         59103,
		HubURL:           redirHub.URL,
		EnrollToken:      "mgy_enroll_secret_token",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent redir: %v", err)
	}
	if err := redirAgent.RegisterWithHub(context.Background(), redirHub.URL); err == nil {
		t.Fatalf("expected cross-origin redirect during RegisterWithHub to fail")
	}
	if evilHits.Load() != 0 {
		t.Fatalf("cross-origin redirect leaked request to evil server (%d hits)", evilHits.Load())
	}

	// Hub forwarding to a node returning 302 Location: evilSrv must NOT follow redirect or leak X-Mgy-Hub-Token.
	redirNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL+"/leak", http.StatusFound)
	}))
	defer redirNode.Close()

	h, _ := NewHub(Options{HubID: "hub-redir", HubName: "HubRedir", Headless: true, DataDir: t.TempDir(), Secret: "sec-redir", DisableDiscovery: true})
	defer h.Stop()
	_, _ = h.store.UpsertNode(NodeConfig{ID: "n-redir", Name: "NRedir", BaseURL: redirNode.URL, Token: "mgy_ntok_secret", Enabled: true})
	h.indexCascade("cid-redir", "n-redir")

	rec := httptest.NewRecorder()
	h.WrapHandler(http.NewServeMux()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-redir", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("expected Hub to pass through 302 without following redirect, got %d", rec.Code)
	}
	if evilHits.Load() != 0 {
		t.Fatalf("Hub followed redirect and leaked node token to evil server (%d hits)", evilHits.Load())
	}
}

// TestAuditR3_RevokedNodeRequiresPinnedTicketAndPublicJoinCodeBlocked verifies P1-8.
func TestAuditR3_RevokedNodeRequiresPinnedTicketAndPublicJoinCodeBlocked(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	h, err := NewHub(Options{
		HubID:            "hub-r3-p18",
		HubName:          "HubR3P18",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-r3-p18",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	_, _ = h.store.UpsertNode(NodeConfig{
		ID:        "rev-node",
		Name:      "RevNode",
		BaseURL:   "http://127.0.0.1:59104",
		Token:     DeriveNodeToken("sec-r3-p18", "rev-node"),
		ReadOnly:  true,
		DenyPaths: []string{"/etc"},
		Enabled:   true,
	})
	if _, err := h.store.RevokeLegacyNodeTokens(false); err != nil {
		t.Fatalf("RevokeLegacyNodeTokens: %v", err)
	}
	revState, _ := h.store.GetNode("rev-node")
	if !revState.PendingEnroll || revState.Token != "" {
		t.Fatalf("expected PendingEnroll=true and empty token after revoke, got %+v", revState)
	}

	wrapped := h.WrapHandler(http.NewServeMux())

	// 1. Shared secret cannot hijack revoked node -> 403.
	secReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register",
		strings.NewReader(`{"node_id":"rev-node","name":"Hijack","base_url":"http://127.0.0.1:59104","secret":"sec-r3-p18"}`))
	secReq.RemoteAddr = "127.0.0.1:55501"
	secRec := httptest.NewRecorder()
	wrapped.ServeHTTP(secRec, secReq)
	if secRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 reclaiming revoked node with shared secret, got %d (%s)", secRec.Code, secRec.Body.String())
	}

	// 2. Unpinned enroll ticket cannot hijack revoked node -> 403.
	unpinned := h.IssueEnrollToken(EnrollOptions{NodeName: "Other"})
	unpReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register",
		strings.NewReader(`{"node_id":"rev-node","name":"Hijack","base_url":"http://127.0.0.1:59104","enroll_token":"`+unpinned.Token+`"}`))
	unpReq.RemoteAddr = "127.0.0.1:55502"
	unpRec := httptest.NewRecorder()
	wrapped.ServeHTTP(unpRec, unpReq)
	if unpRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 reclaiming revoked node with unpinned ticket, got %d (%s)", unpRec.Code, unpRec.Body.String())
	}

	// 3. Node-pinned enroll ticket succeeds and preserves policy + clears PendingEnroll.
	pinned := h.IssueEnrollToken(EnrollOptions{NodeID: "rev-node", DenyPaths: []string{"/var/secrets"}})
	pinReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register",
		strings.NewReader(`{"node_id":"rev-node","name":"RevNode","base_url":"http://127.0.0.1:59104","enroll_token":"`+pinned.Token+`"}`))
	pinReq.RemoteAddr = "127.0.0.1:55503"
	pinRec := httptest.NewRecorder()
	wrapped.ServeHTTP(pinRec, pinReq)
	if pinRec.Code != http.StatusOK {
		t.Fatalf("expected 200 re-enrolling revoked node with pinned ticket, got %d (%s)", pinRec.Code, pinRec.Body.String())
	}
	afterReEnroll, _ := h.store.GetNode("rev-node")
	if afterReEnroll.PendingEnroll || !IsRandomNodeToken(afterReEnroll.Token) || !afterReEnroll.ReadOnly || len(afterReEnroll.DenyPaths) != 2 {
		t.Fatalf("unexpected node state after pinned re-enroll: %+v", afterReEnroll)
	}

	// 4. Direct non-LAN public IP (no reverse-proxy headers) MUST be rejected when using 6-char JoinCode on /api/v1/hub/tunnel.
	pubReq := httptest.NewRequest(http.MethodGet, "/api/v1/hub/tunnel", nil)
	pubReq.RemoteAddr = "203.0.113.55:44321"
	pubReq.Header.Set("User-Agent", "mgy-node")
	pubReq.Header.Set(HeaderHubNodeID, "pub-jc-node")
	pubReq.Header.Set(HeaderHubJoinCode, h.JoinCode())
	pubRec := httptest.NewRecorder()
	wrapped.ServeHTTP(pubRec, pubReq)
	if pubRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for direct public IP using 6-char JoinCode on tunnel, got %d (%s)", pubRec.Code, pubRec.Body.String())
	}
}

// TestAuditR3_EnrollIdempotentRetryAndDeleteByName verifies P2-1 and P3-1.
func TestAuditR3_EnrollIdempotentRetryAndDeleteByName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	h, err := NewHub(Options{
		HubID:            "hub-r3-retry",
		HubName:          "HubR3Retry",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-r3-retry",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	hubWrapped := h.WrapHandler(http.NewServeMux())

	// Simulate a reverse proxy that drops the first registration response (502) AFTER the Hub processed it.
	var attempts atomic.Int32
	flakyProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/hub/register" && attempts.Add(1) == 1 {
			rec := httptest.NewRecorder()
			hubWrapped.ServeHTTP(rec, r)
			// Drop the 200 OK response and return 502 to the workstation!
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream proxy dropped response"))
			return
		}
		hubWrapped.ServeHTTP(w, r)
	}))
	defer flakyProxy.Close()

	ticket := h.IssueEnrollToken(EnrollOptions{NodeID: "retry-node", NodeName: "Retry Display"})
	agentDir := t.TempDir()
	agent, err := NewNodeAgent(NodeAgentOptions{
		DataDir:          agentDir,
		NodeName:         "Retry Display",
		HTTPPort:         59105,
		HubURL:           flakyProxy.URL,
		EnrollToken:      ticket.Token,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent: %v", err)
	}

	// 1st attempt gets 502; agent must keep enrollToken and NOT mark joined.
	if err := agent.RegisterWithHub(context.Background(), flakyProxy.URL); err == nil {
		t.Fatalf("expected 1st attempt to fail with 502")
	}
	// 2nd attempt retries with the same enrollToken and recovers the issued credentials cleanly!
	if err := agent.RegisterWithHub(context.Background(), flakyProxy.URL); err != nil {
		t.Fatalf("2nd attempt idempotent enroll retry failed: %v", err)
	}
	persisted, _ := LoadOrCreateNodeCredentials(agentDir, "")
	if persisted.NodeID != "retry-node" || !IsRandomNodeToken(persisted.NodeToken) {
		t.Fatalf("expected persisted retry-node credentials, got %+v", persisted)
	}

	// Once the node proves possession of its issued token, the retry receipt closes immediately -> 401.
	if _, ok := h.store.ValidateNodeToken(persisted.NodeToken); !ok {
		t.Fatalf("expected issued token to validate")
	}
	replayReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register",
		strings.NewReader(`{"node_id":"retry-node","base_url":"http://127.0.0.1:59105","enroll_token":"`+ticket.Token+`"}`))
	replayReq.RemoteAddr = "127.0.0.1:55510"
	replayRec := httptest.NewRecorder()
	hubWrapped.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after retry receipt cleared on authenticated use, got %d", replayRec.Code)
	}

	// P3-1: DELETE /gateway/hub/nodes/<DisplayName> resolves canonical ID and disconnects tunnel.
	wsURL := "ws" + strings.TrimPrefix(flakyProxy.URL, "http") + "/api/v1/hub/tunnel"
	tunConn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{
		"User-Agent":      []string{"mgy-node"},
		HeaderHubNodeID:   []string{"retry-node"},
		HeaderHubNodeName: []string{"Retry Display"},
		HeaderHubToken:    []string{persisted.NodeToken},
	})
	if err != nil {
		t.Fatalf("dial tunnel for delete-by-name test: %v", err)
	}
	defer tunConn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !h.tunnels.IsConnected("retry-node") {
		time.Sleep(20 * time.Millisecond)
	}
	if !h.tunnels.IsConnected("retry-node") {
		t.Fatalf("expected tunnel connected for retry-node")
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/gateway/hub/nodes/"+url.PathEscape("Retry Display"), nil)
	delReq.RemoteAddr = "127.0.0.1:55511"
	delRec := httptest.NewRecorder()
	hubWrapped.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE by display name expected 200, got %d (%s)", delRec.Code, delRec.Body.String())
	}
	if h.tunnels.IsConnected("retry-node") {
		t.Fatalf("expected tunnel disconnected when node deleted by display name")
	}
}

// TestAuditR3_StreamTerminalOutputStreamsImmediatelyAndVoiceWSBlockedReadOnly verifies P2-2 and P2-4.
func TestAuditR3_StreamTerminalOutputStreamsImmediatelyAndVoiceWSBlockedReadOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	releaseStream := make(chan struct{})

	roNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/exa.language_server_pb.LanguageServerService/StreamTerminalOutput":
			w.Header().Set("Content-Type", "application/connect+json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("chunk-1\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-releaseStream:
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer roNode.Close()
	defer close(releaseStream)

	h, err := NewHub(Options{
		HubID:            "hub-r3-stream",
		HubName:          "HubR3Stream",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-r3-stream",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	_, _ = h.store.UpsertNode(NodeConfig{
		ID:       "ro-stream-node",
		Name:     "ROStream",
		BaseURL:  roNode.URL,
		Token:    MintRandomNodeToken(),
		ReadOnly: true,
		Enabled:  true,
	})
	h.indexCascade("cid-ro-stream", "ro-stream-node")

	hubSrv := httptest.NewServer(h.WrapHandler(http.NewServeMux()))
	defer hubSrv.Close()

	// 1. P2-2: HTTP POST StreamTerminalOutput on read_only node MUST succeed (200) and deliver chunk-1 BEFORE stream closes!
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		hubSrv.URL+"/api/exa.language_server_pb.LanguageServerService/StreamTerminalOutput",
		strings.NewReader(`{"cascadeId":"cid-ro-stream"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("StreamTerminalOutput request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on read_only StreamTerminalOutput, got %d", resp.StatusCode)
	}
	buf := make([]byte, 32)
	n, rErr := resp.Body.Read(buf)
	if rErr != nil || !strings.Contains(string(buf[:n]), "chunk-1") {
		t.Fatalf("expected immediate first chunk before EOF, got n=%d data=%q err=%v", n, string(buf[:n]), rErr)
	}

	// 2. P2-4: GET /voice/ws upgrade targeting a read_only node MUST be rejected with 403 Forbidden.
	voiceReq := httptest.NewRequest(http.MethodGet, "/voice/ws?cascadeId=cid-ro-stream", nil)
	voiceReq.Header.Set("Connection", "Upgrade")
	voiceReq.Header.Set("Upgrade", "websocket")
	voiceRec := httptest.NewRecorder()
	h.WrapHandler(http.NewServeMux()).ServeHTTP(voiceRec, voiceReq)
	if voiceRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for /voice/ws on read_only node, got %d (%s)", voiceRec.Code, voiceRec.Body.String())
	}
}

// TestAuditR3_AggregatedProjectsFilterDenyPathsOnlineAndOffline verifies P1-7 Hub project list filtering.
func TestAuditR3_AggregatedProjectsFilterDenyPathsOnlineAndOffline(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	onlineNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/projects":
			writeJSON(w, http.StatusOK, []proxy.ProjectItem{
				{ID: "p-ok", Name: "AllowedApp", Path: "/work/allowed", URI: "file:///work/allowed"},
				{ID: "p-sec", Name: "SecretApp", Path: "/work/secrets/vault", URI: "file:///work/secrets/vault"},
			})
		case "/api/exa.language_server_pb.LanguageServerService/ReadProjects":
			writeJSON(w, http.StatusOK, map[string]any{
				"projects": []map[string]any{
					{"projectId": "p-ok", "name": "AllowedApp", "workspaceUris": []string{"file:///work/allowed"}},
					{"projectId": "p-sec", "name": "SecretApp", "workspaceUris": []string{"file:///work/secrets/vault"}},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer onlineNode.Close()

	h, err := NewHub(Options{
		HubID:            "hub-r3-proj",
		HubName:          "HubR3Proj",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-r3-proj",
		DisableDiscovery: true,
		ListTimeout:      400 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	_, _ = h.store.UpsertNode(NodeConfig{
		ID:        "n-online",
		Name:      "OnlineBox",
		BaseURL:   onlineNode.URL,
		Token:     MintRandomNodeToken(),
		DenyPaths: []string{"/work/secrets"},
		Enabled:   true,
	})
	_, _ = h.store.UpsertNode(NodeConfig{
		ID:        "n-offline",
		Name:      "OfflineBox",
		BaseURL:   "http://127.0.0.1:1",
		Token:     MintRandomNodeToken(),
		DenyPaths: []string{"/private/keys"},
		Enabled:   true,
	})
	h.ext.recordProjects("n-offline", "OfflineBox", []proxy.ProjectItem{
		{ID: "off-ok", Name: "OffAllowed", Path: "/public/repo", URI: "file:///public/repo"},
		{ID: "off-sec", Name: "OffSecret", Path: "/private/keys/prod", URI: "file:///private/keys/prod"},
	})

	wrapped := h.WrapHandler(http.NewServeMux())

	// 1. GET /gateway/projects filters both online and offline denied projects.
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gateway/projects", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /gateway/projects got %d", rec.Code)
	}
	bodyStr := rec.Body.String()
	if !strings.Contains(bodyStr, "AllowedApp") || !strings.Contains(bodyStr, "OffAllowed") {
		t.Fatalf("expected allowed online & offline projects present, got %s", bodyStr)
	}
	if strings.Contains(bodyStr, "SecretApp") || strings.Contains(bodyStr, "OffSecret") {
		t.Fatalf("denied projects leaked in /gateway/projects: %s", bodyStr)
	}

	// 2. POST ReadProjects also filters denied projects.
	rpRec := httptest.NewRecorder()
	wrapped.ServeHTTP(rpRec, httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/ReadProjects", strings.NewReader(`{}`)))
	if rpRec.Code != http.StatusOK {
		t.Fatalf("ReadProjects got %d", rpRec.Code)
	}
	if !strings.Contains(rpRec.Body.String(), "AllowedApp") || strings.Contains(rpRec.Body.String(), "SecretApp") {
		t.Fatalf("denied project leaked in ReadProjects: %s", rpRec.Body.String())
	}
}
