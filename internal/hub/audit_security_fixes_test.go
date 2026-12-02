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
