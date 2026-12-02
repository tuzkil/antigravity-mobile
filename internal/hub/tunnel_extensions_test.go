package hub

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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
	"antigravity-mobile/internal/config"
	"antigravity-mobile/internal/e2ee"
	"antigravity-mobile/internal/notifier"
	"antigravity-mobile/internal/proxy"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

func TestReverseTunnelHTTPAndWS(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var seenMu sync.Mutex
	var lastUA, lastXFF, lastOrigin string

	wsUpgrader := websocket.Upgrader{
		CheckOrigin:  func(r *http.Request) bool { return true },
		Subprotocols: []string{"jetski-voice-proto"},
	}

	nodeMux := http.NewServeMux()
	nodeMux.HandleFunc("/gateway/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, proxy.GatewayStatus{
			Status:      "connected",
			GatewayName: "Mac-Studio",
			OS:          "darwin",
		})
	})
	nodeMux.HandleFunc("/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", func(w http.ResponseWriter, r *http.Request) {
		seenMu.Lock()
		lastUA = r.Header.Get("User-Agent")
		lastXFF = r.Header.Get("X-Forwarded-For")
		lastOrigin = r.Header.Get("Origin")
		seenMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"trajectorySummaries": map[string]any{
				"cid-tun-1": map[string]any{
					"summary":       "Tunnel Task",
					"workspaceName": "DemoWS",
				},
			},
		})
	})
	nodeMux.HandleFunc("/voice/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			mt, msg, err := c.ReadMessage()
			if err != nil {
				return
			}
			_ = c.WriteMessage(mt, append([]byte("echo:"), msg...))
		}
	})
	nodeSrv := httptest.NewServer(nodeMux)
	defer nodeSrv.Close()

	hubDir := t.TempDir()
	h, err := NewHub(Options{
		HubName:          "VPS-Hub",
		Headless:         true,
		DataDir:          hubDir,
		Secret:           "tunnel-cluster-secret",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	localFallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	hubSrv := httptest.NewServer(h.WrapHandler(localFallback))
	defer hubSrv.Close()

	// 1. Browser Origin must be rejected on /api/v1/hub/tunnel
	badDialer := websocket.Dialer{}
	badWSURL := NormalizeHubTunnelURL(hubSrv.URL)
	if conn, resp, dErr := badDialer.Dial(badWSURL, http.Header{"Origin": []string{"https://evil.example"}}); dErr == nil {
		_ = conn.Close()
		t.Fatalf("expected browser Origin to be rejected on %s", TunnelPath)
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected HTTP 403 on browser tunnel dial, got resp=%v err=%v", resp, dErr)
	}

	// 2. Start NodeAgent in reverse-tunnel mode
	nodeDir := t.TempDir()
	agent, err := NewNodeAgent(NodeAgentOptions{
		DataDir:          nodeDir,
		NodeName:         "M1-Remote",
		DisableDiscovery: true,
		HubURL:           hubSrv.URL,
		HubSecret:        "tunnel-cluster-secret",
		UseTunnel:        true,
		LocalTarget:      strings.TrimPrefix(nodeSrv.URL, "http://"),
	})
	if err != nil {
		t.Fatalf("NewNodeAgent: %v", err)
	}
	agent.Start(ctx)

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if h.tunnels.IsConnected(agent.NodeID()) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !h.tunnels.IsConnected(agent.NodeID()) {
		t.Fatalf("expected reverse tunnel to connect for node %s", agent.NodeID())
	}

	// 3. HTTP call traverses yamux tunnel and strips reverse-proxy / browser headers
	req, _ := http.NewRequest(http.MethodPost, hubSrv.URL+"/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", bytes.NewReader([]byte("{}")))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "203.0.113.10")
	req.Header.Set("Origin", "https://pwa.example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Hub trajectory request via tunnel: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "cid-tun-1") {
		t.Fatalf("unexpected tunnel trajectory response %d: %s", resp.StatusCode, string(body))
	}

	seenMu.Lock()
	gotUA, gotXFF, gotOrigin := lastUA, lastXFF, lastOrigin
	seenMu.Unlock()
	if gotUA != "mgy-hub" {
		t.Fatalf("expected User-Agent=mgy-hub on node request, got %q", gotUA)
	}
	if gotXFF != "" || gotOrigin != "" {
		t.Fatalf("expected X-Forwarded-For & Origin scrubbed, got xff=%q origin=%q", gotXFF, gotOrigin)
	}

	// 4. WebSocket bridge over yamux tunnel echoes subprotocol cleanly
	wsURL := strings.Replace(hubSrv.URL, "http://", "ws://", 1) + "/voice/ws?cascadeId=cid-tun-1"
	clientDialer := websocket.Dialer{
		Subprotocols: []string{"jetski-voice-proto"},
	}
	wsConn, wsResp, err := clientDialer.Dial(wsURL, http.Header{"User-Agent": []string{"Mozilla/5.0"}})
	if err != nil {
		t.Fatalf("Hub WS dial via tunnel failed: %v", err)
	}
	defer wsConn.Close()
	if wsResp.Header.Get("Sec-WebSocket-Protocol") != "jetski-voice-proto" {
		t.Fatalf("expected Sec-WebSocket-Protocol echoed, got %q", wsResp.Header.Get("Sec-WebSocket-Protocol"))
	}
	if err := wsConn.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatalf("ws WriteMessage: %v", err)
	}
	_, echoMsg, err := wsConn.ReadMessage()
	if err != nil {
		t.Fatalf("ws ReadMessage: %v", err)
	}
	if string(echoMsg) != "echo:ping" {
		t.Fatalf("expected echo:ping, got %q", string(echoMsg))
	}
}

func TestOfflineSnapshotAndRoutePersistence(t *testing.T) {
	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSON(w, http.StatusOK, proxy.GatewayStatus{Status: "connected", GatewayName: "NodeB"})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSON(w, http.StatusOK, map[string]any{
				"trajectorySummaries": map[string]any{
					"cid-off-1": map[string]any{
						"summary":       "Saved Session",
						"workspaceName": "RepoA",
					},
				},
			})
		case "/gateway/projects":
			writeJSON(w, http.StatusOK, []proxy.ProjectItem{
				{ID: "p1", Name: "RepoA", Path: "/Users/dev/RepoA", URI: "file:///Users/dev/RepoA"},
			})
		}
	}))

	hubDir := t.TempDir()
	h, err := NewHub(Options{
		HubName:          "Hub",
		Headless:         true,
		DataDir:          hubDir,
		Secret:           "sec-persist",
		StaticNodes:      []string{"NodeB=" + nodeSrv.URL},
		DisableDiscovery: true,
		ProbeTimeout:     250 * time.Millisecond,
		ListTimeout:      400 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}

	wrapped := h.WrapHandler(http.NotFoundHandler())
	h.ext.indexTerminal("term-1", "NodeB")
	h.ext.indexSidecar("sidecar-1", "NodeB")
	h.ext.indexAutomation("auto-1", "NodeB")

	// Warm caches while online
	recT := httptest.NewRecorder()
	wrapped.ServeHTTP(recT, httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", bytes.NewReader([]byte("{}"))))
	if recT.Code != http.StatusOK || !strings.Contains(recT.Body.String(), "cid-off-1") {
		t.Fatalf("online trajectories failed: %d %s", recT.Code, recT.Body.String())
	}
	recP := httptest.NewRecorder()
	wrapped.ServeHTTP(recP, httptest.NewRequest(http.MethodGet, "/gateway/projects", nil))
	if recP.Code != http.StatusOK || !strings.Contains(recP.Body.String(), "RepoA") {
		t.Fatalf("online projects failed: %d %s", recP.Code, recP.Body.String())
	}

	// Shut down remote node -> Hub must serve cached snapshots marked [NodeB·离线]
	nodeSrv.Close()
	recOffT := httptest.NewRecorder()
	wrapped.ServeHTTP(recOffT, httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", bytes.NewReader([]byte("{}"))))
	if !strings.Contains(recOffT.Body.String(), "[NodeB·离线]") || !strings.Contains(recOffT.Body.String(), "hubOffline") {
		t.Fatalf("expected offline trajectory snapshot with [NodeB·离线], got: %s", recOffT.Body.String())
	}

	recOffP := httptest.NewRecorder()
	wrapped.ServeHTTP(recOffP, httptest.NewRequest(http.MethodGet, "/gateway/projects", nil))
	if !strings.Contains(recOffP.Body.String(), "[NodeB·离线]") {
		t.Fatalf("expected offline project snapshot with [NodeB·离线], got: %s", recOffP.Body.String())
	}

	// Flush hub_routes.json and reload into a new Hub instance
	h.Stop()

	h2, err := NewHub(Options{
		HubName:          "Hub",
		Headless:         true,
		DataDir:          hubDir,
		Secret:           "sec-persist",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub reload: %v", err)
	}
	defer h2.Stop()

	if nid, ok := h2.lookupCascadeNode("cid-off-1"); !ok || nid != "NodeB" {
		t.Fatalf("expected persisted cascade cid-off-1 -> NodeB, got %q (%v)", nid, ok)
	}
	if nid, ok := h2.ext.lookupTerminal("term-1"); !ok || nid != "NodeB" {
		t.Fatalf("expected persisted terminal term-1 -> NodeB, got %q (%v)", nid, ok)
	}
	if nid, ok := h2.ext.lookupSidecar("sidecar-1"); !ok || nid != "NodeB" {
		t.Fatalf("expected persisted sidecar sidecar-1 -> NodeB, got %q (%v)", nid, ok)
	}
	if nid, ok := h2.ext.lookupAutomation("auto-1"); !ok || nid != "NodeB" {
		t.Fatalf("expected persisted automation auto-1 -> NodeB, got %q (%v)", nid, ok)
	}
}

func TestExtensionsRoutingAndNodePolicies(t *testing.T) {
	var seenFSPath, seenCreatePath string
	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gateway/terminals":
			writeJSON(w, http.StatusOK, map[string]any{
				"terminals": []map[string]any{{"id": "t-remote", "title": "zsh"}},
			})
		case r.URL.Path == "/gateway/terminal/create":
			writeJSON(w, http.StatusOK, map[string]any{"id": "t-created"})
		case r.URL.Path == "/gateway/terminal/input":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		case r.URL.Path == "/gateway/automations":
			writeJSON(w, http.StatusOK, map[string]any{
				"automations": []map[string]any{{"sidecarId": "daily-digest", "name": "Daily Digest"}},
				"events":      []map[string]any{},
			})
		case r.URL.Path == "/gateway/automations/manage":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		case strings.HasPrefix(r.URL.Path, "/gateway/sidecar-ui/demo-plugin/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("sidecar-ok"))
		case r.URL.Path == "/gateway/projects/clone":
			writeJSON(w, http.StatusOK, map[string]any{"jobId": "job-42", "status": "running"})
		case r.URL.Path == "/gateway/projects/clone/status":
			writeJSON(w, http.StatusOK, map[string]any{"jobId": "job-42", "status": "done"})
		case r.URL.Path == "/gateway/projects/create":
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			seenCreatePath, _ = m["path"].(string)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": seenCreatePath})
		case r.URL.Path == "/gateway/fs/dirs":
			seenFSPath = r.URL.Query().Get("path")
			writeJSON(w, http.StatusOK, map[string]any{"path": seenFSPath, "dirs": []string{}})
		case r.URL.Path == "/gateway/fs/mkdir":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer nodeSrv.Close()

	h, err := NewHub(Options{
		HubName:          "Hub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-ext",
		StaticNodes:      []string{"NodeR=" + nodeSrv.URL},
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()
	wrapped := h.WrapHandler(http.NotFoundHandler())

	// Path encoding/decoding roundtrip
	enc := EncodeNodePath("NodeR", "/Users/alice/app")
	if nid, clean, ok := DecodeNodePath(enc); !ok || nid != "NodeR" || clean != "/Users/alice/app" {
		t.Fatalf("DecodeNodePath failed: nid=%q clean=%q ok=%v", nid, clean, ok)
	}

	// Terminals list & route
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gateway/terminals", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "t-remote") {
		t.Fatalf("/gateway/terminals failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/terminal/input", strings.NewReader(`{"terminalId":"t-remote","input":"ls\n"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("/gateway/terminal/input failed: %d %s", rec.Code, rec.Body.String())
	}

	// Automations & sidecar-ui
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gateway/automations", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "daily-digest") {
		t.Fatalf("/gateway/automations failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gateway/sidecar-ui/daily-digest/", nil))
	// Demo test uses "demo-plugin", verify sidecar indexing via daily-digest vs explicit node
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gateway/sidecar-ui/demo-plugin/?node=NodeR", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "sidecar-ok" {
		t.Fatalf("/gateway/sidecar-ui failed: %d %s", rec.Code, rec.Body.String())
	}

	// projects/create strips DecodeNodePath marker
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/projects/create", strings.NewReader(`{"path":"`+enc+`"}`)))
	if rec.Code != http.StatusOK || seenCreatePath != "/Users/alice/app" {
		t.Fatalf("/gateway/projects/create failed: code=%d seen=%q body=%s", rec.Code, seenCreatePath, rec.Body.String())
	}

	// projects/clone + clone/status 1h-TTL tracking
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/projects/clone", strings.NewReader(`{"repoUrl":"https://github.com/a/b","targetDir":"/Users/alice/b"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("/gateway/projects/clone failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gateway/projects/clone/status?jobId=job-42", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"done"`) {
		t.Fatalf("/gateway/projects/clone/status failed: %d %s", rec.Code, rec.Body.String())
	}

	// fs/dirs & DenyPaths + ReadOnly policy enforcement
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gateway/fs/dirs?path=/Users/alice/app%20%5BNodeR%5D", nil))
	if rec.Code != http.StatusOK || seenFSPath != "/Users/alice/app" {
		t.Fatalf("/gateway/fs/dirs failed: %d seen=%q", rec.Code, seenFSPath)
	}

	nodeCfg, _ := h.store.GetNode("NodeR")
	nodeCfg.ReadOnly = true
	nodeCfg.DenyPaths = []string{"/Users/secret"}
	if _, err := h.store.UpsertNode(nodeCfg); err != nil {
		t.Fatalf("UpsertNode policy: %v", err)
	}

	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/fs/mkdir", strings.NewReader(`{"nodeId":"NodeR","parentPath":"/Users/ok","name":"sub"}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on read-only node write, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gateway/fs/dirs?node=NodeR&path=/Users/secret/keys", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on denied path, got %d", rec.Code)
	}
}

func TestHiddenSubagentProbeAndStop(t *testing.T) {
	stoppedID := ""
	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSON(w, http.StatusOK, map[string]any{"trajectorySummaries": map[string]any{}})
		case "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["cascadeId"] == "subagent-hidden-1" {
				writeJSON(w, http.StatusOK, map[string]any{"trajectory": map[string]any{"cascadeId": "subagent-hidden-1"}})
				return
			}
			http.NotFound(w, r)
		case "/gateway/subagent/stop":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			stoppedID, _ = req["conversationId"].(string)
			writeJSON(w, http.StatusOK, map[string]any{"stopped": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer nodeSrv.Close()

	h, err := NewHub(Options{
		HubName:          "Hub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-sub",
		StaticNodes:      []string{"Worker1=" + nodeSrv.URL},
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()
	wrapped := h.WrapHandler(http.NotFoundHandler())

	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/subagent/stop", strings.NewReader(`{"conversationId":"subagent-hidden-1"}`)))
	if rec.Code != http.StatusOK || stoppedID != "subagent-hidden-1" {
		t.Fatalf("expected hidden subagent stop routed to Worker1, code=%d stoppedID=%q body=%s", rec.Code, stoppedID, rec.Body.String())
	}
}

func TestE2EEHubCorePathsAllowed(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok:" + r.URL.Path))
	})
	guarded := e2ee.RelayGuardMiddlewareWithOptions(inner, e2ee.RelayGuardOptions{})

	for _, tc := range []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodPost, "/api/v1/hub/register", http.StatusOK},
		{http.MethodGet, "/api/v1/hub/tunnel", http.StatusOK},
		{http.MethodPost, "/api/v1/hub/internal/event", http.StatusOK},
		{http.MethodGet, "/gateway/status", http.StatusUpgradeRequired},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req = req.WithContext(e2ee.WithRelayTransport(req.Context()))
		rec := httptest.NewRecorder()
		guarded.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("%s %s expected status %d, got %d (%s)", tc.method, tc.path, tc.want, rec.Code, rec.Body.String())
		}
	}
}

func TestConfigPushRedactKeepLabel(t *testing.T) {
	t.Setenv("MGY_PUSH_REDACT", "1")
	t.Setenv("MGY_PUSH_REDACT_KEEP_LABEL", "")
	cfg := config.GetNotificationConfig()
	if !cfg.PushRedact || cfg.PushRedactKeepLabel {
		t.Fatalf("expected PushRedact=true and PushRedactKeepLabel=false by default, got %+v", cfg)
	}

	t.Setenv("MGY_PUSH_REDACT_KEEP_LABEL", "1")
	cfg = config.GetNotificationConfig()
	if !cfg.PushRedactKeepLabel {
		t.Fatalf("expected PushRedactKeepLabel=true when MGY_PUSH_REDACT_KEEP_LABEL=1")
	}
}

func TestHandleNodeRegisterSecurityAndTunnelBypass(t *testing.T) {
	h, err := NewHub(Options{
		HubName:          "Sec-Hub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-reg-123",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()
	wrapped := h.WrapHandler(http.NotFoundHandler())

	// 1. Proxied / non-LAN callers with transport="lan", "", or "TUNNEL" must get 403.
	for _, tc := range []struct {
		name string
		body string
		xff  string
		addr string
	}{
		{"proxied lan", `{"name":"N1","port":58900,"transport":"lan","secret":"sec-reg-123"}`, "203.0.113.10", "127.0.0.1:4100"},
		{"proxied empty", `{"name":"N1","port":58900,"secret":"sec-reg-123"}`, "203.0.113.11", "127.0.0.1:4101"},
		{"case-variant TUNNEL", `{"name":"N1","port":58900,"transport":"TUNNEL","secret":"sec-reg-123"}`, "", "203.0.113.12:4102"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register", strings.NewReader(tc.body))
		req.RemoteAddr = tc.addr
		if tc.xff != "" {
			req.Header.Set("X-Forwarded-For", tc.xff)
		}
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: expected 403, got %d (%s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 2. transport="tunnel" with bad auth gets 401 and triggers failed-auth throttling (429 + Retry-After: 300).
	for i := 1; i <= 10; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register", strings.NewReader(`{"node_id":"bad-tun","name":"Bad","transport":"tunnel","secret":"wrong"}`))
		req.RemoteAddr = "127.0.0.1:5000"
		req.Header.Set("X-Forwarded-For", "198.51.100.77")
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if i < 10 && rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad auth #%d: expected 401, got %d", i, rec.Code)
		}
		if i == 10 {
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "300" {
				t.Fatalf("bad auth #10: expected 429 + Retry-After=300, got %d (%q)", rec.Code, rec.Header().Get("Retry-After"))
			}
		}
	}

	// 3a. Proxied 6-char join_code MUST be rejected over public reverse proxies.
	proxiedJCReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register", strings.NewReader(`{"node_id":"TunNodeJC","name":"TunNodeJC","transport":"tunnel","join_code":"`+h.JoinCode()+`"}`))
	proxiedJCReq.RemoteAddr = "127.0.0.1:5001"
	proxiedJCReq.Header.Set("X-Forwarded-For", "198.51.100.87")
	proxiedJCRec := httptest.NewRecorder()
	wrapped.ServeHTTP(proxiedJCRec, proxiedJCReq)
	if proxiedJCRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for proxied 6-char join_code, got %d %s", proxiedJCRec.Code, proxiedJCRec.Body.String())
	}

	// 3b. Valid transport="tunnel" from proxied public IP using a one-time enroll_token succeeds
	//     (ignoring malicious base_url & weak caller-supplied node_token) and mints an independent random node_token.
	ticket := h.IssueEnrollToken(EnrollOptions{NodeName: "TunNodeA"})
	regReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register", strings.NewReader(`{"node_id":"TunNodeA","name":"TunNodeA","transport":"tunnel","base_url":"http://169.254.169.254/latest","node_token":"weak-attacker-token","enroll_token":"`+ticket.Token+`"}`))
	regReq.RemoteAddr = "127.0.0.1:5001"
	regReq.Header.Set("X-Forwarded-For", "198.51.100.88")
	regRec := httptest.NewRecorder()
	wrapped.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusOK {
		t.Fatalf("valid tunnel register failed: %d %s", regRec.Code, regRec.Body.String())
	}
	var regResp RegisterNodeResponse
	if err := json.Unmarshal(regRec.Body.Bytes(), &regResp); err != nil {
		t.Fatalf("decode register resp: %v", err)
	}
	if regResp.NodeToken == "weak-attacker-token" || !IsRandomNodeToken(regResp.NodeToken) {
		t.Fatalf("expected Hub-issued random node_token instead of weak caller token, got %q", regResp.NodeToken)
	}
	stored, ok := h.store.GetNode("TunNodeA")
	if !ok || stored.BaseURL != "http://TunNodeA.tunnel.mgy.local" || stored.Transport != TransportTunnel {
		t.Fatalf("unexpected stored tunnel node: ok=%v cfg=%+v", ok, stored)
	}

	// 4. Existing-node takeover protection: re-registering existing node_id (even case-variant) without matching node_token -> 409;
	//    with matching node_token -> 200.
	hijackReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register", strings.NewReader(`{"node_id":"tunnodea","name":"Hijack","transport":"tunnel","secret":"sec-reg-123"}`))
	hijackReq.RemoteAddr = "127.0.0.1:5002"
	hijackReq.Header.Set("X-Forwarded-For", "198.51.100.89")
	hijackRec := httptest.NewRecorder()
	wrapped.ServeHTTP(hijackRec, hijackReq)
	if hijackRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on existing node takeover without token, got %d (%s)", hijackRec.Code, hijackRec.Body.String())
	}

	reRegReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register", strings.NewReader(`{"node_id":"tunnodea","name":"TunNodeA","transport":"tunnel","secret":"sec-reg-123","node_token":"`+regResp.NodeToken+`"}`))
	reRegReq.RemoteAddr = "127.0.0.1:5003"
	reRegReq.Header.Set("X-Forwarded-For", "198.51.100.89")
	reRegRec := httptest.NewRecorder()
	wrapped.ServeHTTP(reRegRec, reRegReq)
	if reRegRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on legitimate re-registration with matching node_token, got %d (%s)", reRegRec.Code, reRegRec.Body.String())
	}

	// 5. SSRF check on LAN registration: public/metadata base_url rejected with 400.
	ssrfReq := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register", strings.NewReader(`{"node_id":"lan-ssrf","name":"SSRF","transport":"lan","base_url":"http://169.254.169.254:80","secret":"sec-reg-123"}`))
	ssrfReq.RemoteAddr = "127.0.0.1:5004"
	ssrfRec := httptest.NewRecorder()
	wrapped.ServeHTTP(ssrfRec, ssrfReq)
	if ssrfRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 SSRF rejection on LAN register, got %d (%s)", ssrfRec.Code, ssrfRec.Body.String())
	}

	// 6. Per-IP registerRL rate limit (20/min, normalized across IPv6 /64).
	for i := 1; i <= 21; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/hub/register", strings.NewReader(`{invalid`))
		req.RemoteAddr = "127.0.0.1:5005"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("2001:db8:1:2::%x", i))
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if i <= 20 && rec.Code != http.StatusBadRequest {
			t.Fatalf("registerRL #%d: expected 400, got %d", i, rec.Code)
		}
		if i == 21 && (rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "60") {
			t.Fatalf("registerRL #21: expected 429 + Retry-After=60, got %d (%q)", rec.Code, rec.Header().Get("Retry-After"))
		}
	}
}

func TestHandleTunnelPublicSecurityHardening(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nodeMux := http.NewServeMux()
	nodeMux.HandleFunc("/gateway/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, proxy.GatewayStatus{Status: "connected", GatewayName: "TunNode-A"})
	})
	nodeMux.HandleFunc("/gateway/big", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"bytes": len(body)})
	})
	nodeSrv := httptest.NewServer(nodeMux)
	defer nodeSrv.Close()

	h, err := NewHub(Options{
		HubName:          "Tunnel-Sec-Hub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "tun-sec-secret",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()
	wrapped := h.WrapHandler(http.NotFoundHandler())
	hubSrv := httptest.NewServer(wrapped)
	defer hubSrv.Close()

	wsURL := NormalizeHubTunnelURL(hubSrv.URL)

	// 1. Browser fingerprint rejection without Origin (Sec-Fetch-Site and Mozilla UA) + Origin != "".
	for _, tc := range []struct {
		name string
		hdr  http.Header
	}{
		{"Origin header", http.Header{"Origin": []string{"https://evil.example"}}},
		{"Sec-Fetch-Site without Origin", http.Header{"Sec-Fetch-Site": []string{"cross-site"}}},
		{"Browser Mozilla UA without Origin", http.Header{"User-Agent": []string{"Mozilla/5.0 (Macintosh)"}}},
	} {
		if conn, resp, dErr := websocket.DefaultDialer.Dial(wsURL, tc.hdr); dErr == nil {
			_ = conn.Close()
			t.Fatalf("%s: expected 403 rejection", tc.name)
		} else if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: expected HTTP 403, got resp=%v err=%v", tc.name, resp, dErr)
		}
	}

	// 2. Connect legitimate NodeAgent ("NodeAlpha") over tunnel.
	agent, err := NewNodeAgent(NodeAgentOptions{
		DataDir:          t.TempDir(),
		NodeName:         "NodeAlpha",
		DisableDiscovery: true,
		HubURL:           hubSrv.URL,
		HubSecret:        "tun-sec-secret",
		UseTunnel:        true,
		LocalTarget:      strings.TrimPrefix(nodeSrv.URL, "http://"),
	})
	if err != nil {
		t.Fatalf("NewNodeAgent: %v", err)
	}
	agent.Start(ctx)

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if h.tunnels.IsConnected(agent.NodeID()) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !h.tunnels.IsConnected(agent.NodeID()) {
		t.Fatalf("expected reverse tunnel connected for %s", agent.NodeID())
	}

	// 3. Existing-node takeover protection: attacker with valid JoinCode/Secret targeting NodeAlpha (even case-variant)
	//    without matching NodeToken gets 409, and NodeAlpha's active session remains intact.
	takeoverHdr := http.Header{
		"User-Agent":      []string{"mgy-node"},
		HeaderHubNodeID:   []string{strings.ToUpper(agent.NodeID())},
		HeaderHubSecret:   []string{"tun-sec-secret"},
		HeaderHubJoinCode: []string{h.JoinCode()},
		"X-Forwarded-For": []string{"203.0.113.55"},
	}
	if conn, resp, dErr := websocket.DefaultDialer.Dial(wsURL, takeoverHdr); dErr == nil {
		_ = conn.Close()
		t.Fatalf("expected takeover attempt without node_token to be rejected")
	} else if resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on takeover attempt, got resp=%v err=%v", resp, dErr)
	}
	if !h.tunnels.IsConnected(agent.NodeID()) {
		t.Fatalf("expected genuine NodeAlpha tunnel to stay connected after rejected takeover")
	}

	// 4. Disabled node takeover via JoinCode gets 403.
	if _, err := h.store.UpsertNode(NodeConfig{
		ID:      "DisabledNode",
		Name:    "DisabledNode",
		BaseURL: "http://127.0.0.1:59999",
		Token:   "tok-disabled",
		Enabled: false,
	}); err != nil {
		t.Fatalf("UpsertNode disabled: %v", err)
	}
	disHdr := http.Header{
		"User-Agent":      []string{"mgy-node"},
		HeaderHubNodeID:   []string{"disablednode"},
		HeaderHubSecret:   []string{"tun-sec-secret"},
		"X-Forwarded-For": []string{"203.0.113.56"},
	}
	if conn, resp, dErr := websocket.DefaultDialer.Dial(wsURL, disHdr); dErr == nil {
		_ = conn.Close()
		t.Fatalf("expected disabled node tunnel attempt to be rejected")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for disabled node, got resp=%v err=%v", resp, dErr)
	}

	// 5. Valid NodeToken with mismatched HeaderHubNodeID gets 403.
	nodeCfg, _ := h.store.GetNode(agent.NodeID())
	mismatchHdr := http.Header{
		"User-Agent":      []string{"mgy-node"},
		HeaderHubNodeID:   []string{"some-other-node"},
		HeaderHubToken:    []string{nodeCfg.Token},
		"X-Forwarded-For": []string{"203.0.113.57"},
	}
	if conn, resp, dErr := websocket.DefaultDialer.Dial(wsURL, mismatchHdr); dErr == nil {
		_ = conn.Close()
		t.Fatalf("expected mismatched node_id for token to be rejected")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on token/node_id mismatch, got resp=%v err=%v", resp, dErr)
	}

	// 6. Streamed >4 MiB HTTP payload over yamux tunnel succeeds (because yamux frames <= 256 KiB),
	//    while a single >4 MiB raw WebSocket frame directly to HandleTunnel hits SetReadLimit and closes.
	bigPayload := bytes.Repeat([]byte("A"), (4<<20)+512*1024)
	bigReq, _ := http.NewRequest(http.MethodPost, TunnelBaseURL(agent.NodeID())+"/gateway/big", bytes.NewReader(bigPayload))
	bigResp, err := h.rpcClient.Do(bigReq)
	if err != nil {
		t.Fatalf("streamed >4MiB HTTP over yamux tunnel failed: %v", err)
	}
	bigBody, _ := io.ReadAll(bigResp.Body)
	bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusOK || !strings.Contains(string(bigBody), fmt.Sprintf("%d", len(bigPayload))) {
		t.Fatalf("unexpected big payload tunnel response %d: %s", bigResp.StatusCode, string(bigBody))
	}

	rawHdr := http.Header{
		"User-Agent":      []string{"mgy-node"},
		HeaderHubNodeID:   []string{"RawLimitTest"},
		HeaderHubSecret:   []string{"tun-sec-secret"},
		"X-Forwarded-For": []string{"203.0.113.58"},
	}
	rawConn, _, err := websocket.DefaultDialer.Dial(wsURL, rawHdr)
	if err != nil {
		t.Fatalf("dial raw limit test: %v", err)
	}
	defer rawConn.Close()
	if err := rawConn.WriteMessage(websocket.BinaryMessage, bytes.Repeat([]byte("Z"), (4<<20)+1024)); err == nil {
		_ = rawConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, _, rErr := rawConn.ReadMessage(); rErr == nil {
			t.Fatalf("expected HandleTunnel to close connection after >4MiB raw WS frame")
		}
	}

	// 7. Legitimate reconnect with matching NodeToken replaces stale session cleanly (101 Switching Protocols).
	reconnHdr := http.Header{
		"User-Agent":    []string{"mgy-node"},
		HeaderHubNodeID: []string{agent.NodeID()},
		HeaderHubToken:  []string{nodeCfg.Token},
	}
	reconnConn, reconnResp, err := websocket.DefaultDialer.Dial(wsURL, reconnHdr)
	if err != nil || reconnResp == nil || reconnResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 Switching Protocols on legitimate NodeToken reconnect, got resp=%v err=%v", reconnResp, err)
	}
	_ = reconnConn.Close()

	// 8. Failed-auth throttling (10 bad auth -> 429 + Retry-After=300) and per-IP rate limit (30/min across IPv6 /64 -> 429 + Retry-After=60).
	for i := 1; i <= 10; i++ {
		req := httptest.NewRequest(http.MethodGet, TunnelPath, nil)
		req.RemoteAddr = "127.0.0.1:6000"
		req.Header.Set("X-Forwarded-For", "198.51.100.200")
		req.Header.Set("User-Agent", "mgy-node")
		req.Header.Set(HeaderHubSecret, "wrong-secret")
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if i < 10 && rec.Code != http.StatusUnauthorized {
			t.Fatalf("tunnel bad auth #%d: expected 401, got %d", i, rec.Code)
		}
		if i == 10 && (rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "300") {
			t.Fatalf("tunnel bad auth #10: expected 429 + Retry-After=300, got %d (%q)", rec.Code, rec.Header().Get("Retry-After"))
		}
	}
	for i := 1; i <= 31; i++ {
		req := httptest.NewRequest(http.MethodGet, TunnelPath, nil)
		req.RemoteAddr = "127.0.0.1:6001"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("2001:db8:9:8::%x", i))
		req.Header.Set("User-Agent", "mgy-node")
		req.Header.Set(HeaderHubNodeID, agent.NodeID())
		req.Header.Set(HeaderHubToken, nodeCfg.Token)
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if i <= 30 && rec.Code == http.StatusTooManyRequests {
			t.Fatalf("tunnel per-IP RL #%d: unexpected early 429", i)
		}
		if i == 31 && (rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "60") {
			t.Fatalf("tunnel per-IP RL #31: expected 429 + Retry-After=60, got %d (%q)", rec.Code, rec.Header().Get("Retry-After"))
		}
	}
}

func TestV130RoutesMultiNodePolicyAndTunnel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu             sync.Mutex
		roHits         []string
		rwHits         []string
		seenSnapURI    string
		seenSnapQuery  string
		seenPrefsLang  string
		seenWFBody     string
		seenLPSBody    string
		seenMPBody     string
		seenSelfApply  bool
		seenDesktopApp bool
		seenStarred    bool
	)

	makeNodeMux := func(tag string, isRO bool) http.Handler {
		mux := http.NewServeMux()
		mux.HandleFunc("/gateway/status", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, proxy.GatewayStatus{Status: "connected", GatewayName: tag})
		})
		mux.HandleFunc("/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", func(w http.ResponseWriter, r *http.Request) {
			cid := "cid-" + tag
			wsURI := "file:///Users/ok/" + tag
			writeJSON(w, http.StatusOK, map[string]any{
				"trajectorySummaries": map[string]any{
					cid: map[string]any{
						"summary":       "Task " + tag,
						"workspaceName": "WS-" + tag,
						"workspaces":    []map[string]any{{"workspaceFolderAbsoluteUri": wsURI}},
					},
				},
			})
		})
		mux.HandleFunc("/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", func(w http.ResponseWriter, r *http.Request) {
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			if m["cascadeId"] == "cid-rw-uncached" {
				writeJSON(w, http.StatusOK, map[string]any{
					"trajectory": map[string]any{
						"metadata": map[string]any{
							"workspaces": []map[string]any{{"workspaceFolderAbsoluteUri": "file:///Users/secret/uncached-repo"}},
						},
					},
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"trajectory": map[string]any{}})
		})
		mux.HandleFunc("/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectorySteps", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if isRO {
				roHits = append(roHits, r.URL.Path)
			} else {
				rwHits = append(rwHits, r.URL.Path)
			}
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"steps": []any{map[string]any{"type": "CORTEX_STEP_TYPE_USER_INPUT"}}})
		})
		mux.HandleFunc("/gateway/self/update", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": tag})
		})
		mux.HandleFunc("/gateway/self/update/apply", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenSelfApply = true
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": true, "node": tag})
		})
		mux.HandleFunc("/gateway/ai-assist/models", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if isRO {
				roHits = append(roHits, r.URL.Path)
			} else {
				rwHits = append(rwHits, r.URL.Path)
			}
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"models": []string{"m-" + tag}})
		})
		mux.HandleFunc("/gateway/ai-assist/prefs", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if isRO {
				roHits = append(roHits, r.URL.Path+":"+r.Method)
			} else {
				rwHits = append(rwHits, r.URL.Path+":"+r.Method)
				if r.Method != http.MethodGet {
					seenPrefsLang = r.Header.Get("Accept-Language")
				}
			}
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": tag})
		})
		mux.HandleFunc("/gateway/ai-assist/translate", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if isRO {
				roHits = append(roHits, r.URL.Path)
			} else {
				rwHits = append(rwHits, r.URL.Path)
			}
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"targetLang": "en", "translations": map[string]string{"1": "ok-" + tag}})
		})
		mux.HandleFunc("/gateway/cascade/permissions", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"mode": "auto", "node": tag})
		})
		mux.HandleFunc("/gateway/workflow-templates", func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			if isRO {
				roHits = append(roHits, r.URL.Path+":"+r.Method)
			} else {
				rwHits = append(rwHits, r.URL.Path+":"+r.Method)
				if r.Method != http.MethodGet {
					seenWFBody = string(raw)
				}
			}
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"node": tag, "templates": []any{}})
		})
		mux.HandleFunc("/gateway/launchpad-shortcuts", func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			if isRO {
				roHits = append(roHits, r.URL.Path+":"+r.Method)
			} else {
				rwHits = append(rwHits, r.URL.Path+":"+r.Method)
				if r.Method != http.MethodGet {
					seenLPSBody = string(raw)
				}
			}
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"node": tag, "items": []any{}})
		})
		mux.HandleFunc("/gateway/model-preferences", func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			if isRO {
				roHits = append(roHits, r.URL.Path+":"+r.Method)
			} else {
				rwHits = append(rwHits, r.URL.Path+":"+r.Method)
				if r.Method != http.MethodGet {
					seenMPBody = string(raw)
				}
			}
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"node": tag})
		})
		mux.HandleFunc("/gateway/diagnostics/logs", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"gateway_name": tag, "lines": []string{"log-" + tag}})
		})
		mux.HandleFunc("/gateway/cascade/proceed/dismiss", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cascadeId": "cid-" + tag, "dismissedAtStep": 7})
		})
		mux.HandleFunc("/gateway/cascade/star", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenStarred = true
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "starred": true})
		})
		mux.HandleFunc("/gateway/worktree/pr", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "prUrl": "https://example.com/pr/1"})
		})
		mux.HandleFunc("/gateway/artifacts/snapshots", func(w http.ResponseWriter, r *http.Request) {
			var m map[string]any
			if r.Method == http.MethodPost {
				_ = json.NewDecoder(r.Body).Decode(&m)
				mu.Lock()
				seenSnapURI, _ = m["artifactUri"].(string)
				mu.Unlock()
			} else {
				mu.Lock()
				seenSnapQuery = r.URL.Query().Get("artifactUri")
				mu.Unlock()
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": tag, "snapshots": []any{}})
		})
		mux.HandleFunc("/gateway/desktop/update", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if isRO {
				roHits = append(roHits, r.URL.Path)
			}
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": tag})
		})
		mux.HandleFunc("/gateway/desktop/changelog", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if isRO {
				roHits = append(roHits, r.URL.Path+":"+r.Method)
			}
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": tag})
		})
		mux.HandleFunc("/gateway/desktop/update/apply", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenDesktopApp = true
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": tag})
		})
		return mux
	}

	roSrv := httptest.NewServer(makeNodeMux("ro", true))
	defer roSrv.Close()
	rwSrv := httptest.NewServer(makeNodeMux("rw", false))
	defer rwSrv.Close()

	sender := newCaptureSender()
	hubNotif := notifier.NewNotifierWithSender(config.NotificationConfig{Enabled: true}, sender)
	hubNotif.SetGatewayIdentity("hub-v130", "V130-Hub")

	h, err := NewHub(Options{
		HubID:            "hub-v130",
		HubName:          "V130-Hub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "v130-secret",
		DisableDiscovery: true,
		ReadOnlyDefault:  "tun-ro",
		WriteDefault:     "tun-rw",
		Notifier:         hubNotif,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	localMux := http.NewServeMux()
	localMux.HandleFunc("/gateway/self/update", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": "hub-local"})
	})
	localMux.HandleFunc("/gateway/diagnostics/logs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"gateway_name": "hub-local", "lines": []string{"hub-log"}})
	})
	wrapped := h.WrapHandler(localMux)
	hubSrv := httptest.NewServer(wrapped)
	defer hubSrv.Close()

	startTunnelNode := func(id, target string) {
		nodeDir := t.TempDir()
		if err := SaveNodeCredentials(nodeDir, NodeCredentials{NodeID: id, NodeName: id}); err != nil {
			t.Fatalf("SaveNodeCredentials %s: %v", id, err)
		}
		ag, err := NewNodeAgent(NodeAgentOptions{
			DataDir:          nodeDir,
			NodeName:         id,
			DisableDiscovery: true,
			HubURL:           hubSrv.URL,
			HubSecret:        "v130-secret",
			UseTunnel:        true,
			LocalTarget:      strings.TrimPrefix(target, "http://"),
		})
		if err != nil {
			t.Fatalf("NewNodeAgent %s: %v", id, err)
		}
		ag.Start(ctx)
		dl := time.Now().Add(4 * time.Second)
		for time.Now().Before(dl) {
			if h.tunnels.IsConnected(ag.NodeID()) {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("tunnel %s failed to connect", id)
	}
	startTunnelNode("tun-ro", roSrv.URL)
	startTunnelNode("tun-rw", rwSrv.URL)

	// Apply ReadOnly + DenyPaths to tun-ro and DenyPaths to tun-rw
	roCfg, _ := h.store.GetNode("tun-ro")
	roCfg.ReadOnly = true
	roCfg.DenyPaths = []string{"/Users/secret"}
	_, _ = h.store.UpsertNode(roCfg)

	rwCfg, _ := h.store.GetNode("tun-rw")
	rwCfg.DenyPaths = []string{"/Users/secret"}
	_, _ = h.store.UpsertNode(rwCfg)

	// Warm cascadeIndex + cascadeWorkspaces
	recTraj := httptest.NewRecorder()
	wrapped.ServeHTTP(recTraj, httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", strings.NewReader("{}")))
	if recTraj.Code != http.StatusOK {
		t.Fatalf("warm trajectories failed: %d", recTraj.Code)
	}

	// 1. /gateway/hub/pair/{start,confirm}: rejects remote/non-admin (403), rejects tunnel.mgy.local (400),
	//    and works for LAN node alongside active tunnel nodes.
	nonAdminPair := httptest.NewRequest(http.MethodPost, "/gateway/hub/pair/start", strings.NewReader(`{"target":"127.0.0.1:58900"}`))
	nonAdminPair.RemoteAddr = "203.0.113.99:1234"
	nonAdminRec := httptest.NewRecorder()
	wrapped.ServeHTTP(nonAdminRec, nonAdminPair)
	if nonAdminRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin pair/start, got %d", nonAdminRec.Code)
	}
	tunPair := httptest.NewRequest(http.MethodPost, "/gateway/hub/pair/start", strings.NewReader(`{"target":"http://tun-rw.tunnel.mgy.local"}`))
	tunPair.RemoteAddr = "127.0.0.1:1234"
	tunPairRec := httptest.NewRecorder()
	wrapped.ServeHTTP(tunPairRec, tunPair)
	if tunPairRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting tunnel.mgy.local pair/start, got %d", tunPairRec.Code)
	}
	// LAN pair coexistence
	var pairAgent *NodeAgent
	pairSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pairAgent.WrapHandler(http.NotFoundHandler()).ServeHTTP(w, r)
	}))
	defer pairSrv.Close()
	var gotPairCode string
	pairPort := strings.TrimPrefix(pairSrv.URL, "http://127.0.0.1:")
	pairAgent, _ = NewNodeAgent(NodeAgentOptions{
		DataDir: t.TempDir(), NodeName: "LAN-Pair", DisableDiscovery: true, PassiveStandalone: true,
		OnPairPrompt: func(_, _, code string) { gotPairCode = code },
	})
	_ = pairPort
	startPairReq := httptest.NewRequest(http.MethodPost, "/gateway/hub/pair/start", strings.NewReader(`{"target":"`+pairSrv.URL+`"}`))
	startPairReq.RemoteAddr = "127.0.0.1:1234"
	startPairRec := httptest.NewRecorder()
	wrapped.ServeHTTP(startPairRec, startPairReq)
	if startPairRec.Code != http.StatusOK || gotPairCode == "" {
		t.Fatalf("LAN pair/start failed: %d %s code=%q", startPairRec.Code, startPairRec.Body.String(), gotPairCode)
	}
	var startRes HubPairStartResult
	_ = json.Unmarshal(startPairRec.Body.Bytes(), &startRes)
	confirmReq := httptest.NewRequest(http.MethodPost, "/gateway/hub/pair/confirm", strings.NewReader(`{"base_url":"`+pairSrv.URL+`","challenge_id":"`+startRes.ChallengeID+`","code":"`+gotPairCode+`"}`))
	confirmReq.RemoteAddr = "127.0.0.1:1234"
	confirmRec := httptest.NewRecorder()
	wrapped.ServeHTTP(confirmRec, confirmReq)
	if confirmRec.Code != http.StatusOK {
		t.Fatalf("LAN pair/confirm failed: %d %s", confirmRec.Code, confirmRec.Body.String())
	}
	_ = h.store.RemoveNode(pairAgent.NodeID())

	// 2. /gateway/self/*: unscoped & ?node=local hit Hub local even when Headless=true;
	//    ?node=tun-rw traverses tunnel; /apply blocked on ReadOnly tun-ro (403) & fails closed on unknown (404).
	for _, u := range []string{"/gateway/self/update", "/gateway/self/update?node=local"} {
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "hub-local") {
			t.Fatalf("%s expected hub-local 200, got %d %s", u, rec.Code, rec.Body.String())
		}
	}
	recSelfTun := httptest.NewRecorder()
	wrapped.ServeHTTP(recSelfTun, httptest.NewRequest(http.MethodPost, "/gateway/self/update/apply", strings.NewReader(`{"nodeId":"tun-rw","confirm":true}`)))
	if recSelfTun.Code != http.StatusOK || !seenSelfApply {
		t.Fatalf("/gateway/self/update/apply to tun-rw failed: %d %s", recSelfTun.Code, recSelfTun.Body.String())
	}
	recSelfRO := httptest.NewRecorder()
	wrapped.ServeHTTP(recSelfRO, httptest.NewRequest(http.MethodPost, "/gateway/self/update/apply?node=tun-ro", strings.NewReader(`{"confirm":true}`)))
	if recSelfRO.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on ReadOnly self/update/apply, got %d", recSelfRO.Code)
	}
	recSelfUnk := httptest.NewRecorder()
	wrapped.ServeHTTP(recSelfUnk, httptest.NewRequest(http.MethodGet, "/gateway/self/update?node=does-not-exist", nil))
	if recSelfUnk.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown self/update node, got %d", recSelfUnk.Code)
	}

	// 3. /gateway/ai-assist/{prefs,models,translate}:
	recModels := httptest.NewRecorder()
	wrapped.ServeHTTP(recModels, httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/models", strings.NewReader(`{}`)))
	if recModels.Code != http.StatusOK || !strings.Contains(recModels.Body.String(), "m-ro") {
		t.Fatalf("expected models on -readonly-default tun-ro, got %d %s", recModels.Code, recModels.Body.String())
	}
	recTrans := httptest.NewRecorder()
	wrapped.ServeHTTP(recTrans, httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/translate", strings.NewReader(`{"targetLang":"en"}`)))
	if recTrans.Code != http.StatusOK || !strings.Contains(recTrans.Body.String(), "ok-ro") {
		t.Fatalf("expected /gateway/ai-assist/translate allowed on ReadOnly -readonly-default, got %d %s", recTrans.Code, recTrans.Body.String())
	}
	recSensRO := httptest.NewRecorder()
	wrapped.ServeHTTP(recSensRO, httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/prefs?node=tun-ro", strings.NewReader(`{"customApiKey":"sk-1"}`)))
	if recSensRO.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on sensitive ai-assist/prefs to ReadOnly node, got %d", recSensRO.Code)
	}
	recBcast := httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/prefs", strings.NewReader(`{"titleTranslateEnabled":true}`))
	recBcast.Header.Set("Accept-Language", "ja-JP")
	bcastW := httptest.NewRecorder()
	wrapped.ServeHTTP(bcastW, recBcast)
	if bcastW.Code != http.StatusOK || !strings.Contains(bcastW.Body.String(), `"rw"`) {
		t.Fatalf("expected broadcast prefs to skip ReadOnly and reach tun-rw, got %d %s", bcastW.Code, bcastW.Body.String())
	}
	mu.Lock()
	gotLang := seenPrefsLang
	mu.Unlock()
	if gotLang != "ja-JP" {
		t.Fatalf("expected Accept-Language=ja-JP preserved in broadcast, got %q", gotLang)
	}

	// 4. /gateway/cascade/permissions: GET allowed on ReadOnly, POST -> 403 (including ?node= and ?mgy_node= bypass!).
	recPermGet := httptest.NewRecorder()
	wrapped.ServeHTTP(recPermGet, httptest.NewRequest(http.MethodGet, "/gateway/cascade/permissions?cascadeId=cid-ro", nil))
	if recPermGet.Code != http.StatusOK {
		t.Fatalf("GET permissions on ReadOnly failed: %d", recPermGet.Code)
	}
	for _, u := range []string{
		"/gateway/cascade/permissions",
		"/gateway/cascade/permissions?node=tun-ro",
		"/gateway/cascade/permissions?mgy_node=tun-ro",
	} {
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, u, strings.NewReader(`{"cascadeId":"cid-ro","mode":"auto"}`)))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST %s expected 403 on ReadOnly node, got %d (%s)", u, rec.Code, rec.Body.String())
		}
	}
	recPermRW := httptest.NewRecorder()
	wrapped.ServeHTTP(recPermRW, httptest.NewRequest(http.MethodPost, "/gateway/cascade/permissions", strings.NewReader(`{"cascadeId":"cid-rw","mode":"auto"}`)))
	if recPermRW.Code != http.StatusOK {
		t.Fatalf("POST permissions to tun-rw failed: %d %s", recPermRW.Code, recPermRW.Body.String())
	}

	// 5. /gateway/workflow-templates, /gateway/launchpad-shortcuts, /gateway/model-preferences
	for _, p := range []string{"/gateway/workflow-templates", "/gateway/launchpad-shortcuts", "/gateway/model-preferences"} {
		gRec := httptest.NewRecorder()
		wrapped.ServeHTTP(gRec, httptest.NewRequest(http.MethodGet, p, nil))
		if gRec.Code != http.StatusOK || !strings.Contains(gRec.Body.String(), `"ro"`) {
			t.Fatalf("GET %s expected -readonly-default tun-ro, got %d %s", p, gRec.Code, gRec.Body.String())
		}
		roRec := httptest.NewRecorder()
		wrapped.ServeHTTP(roRec, httptest.NewRequest(http.MethodPost, p+"?node=tun-ro", strings.NewReader(`{"x":1}`)))
		if roRec.Code != http.StatusForbidden {
			t.Fatalf("POST %s?node=tun-ro expected 403, got %d", p, roRec.Code)
		}
		rwRec := httptest.NewRecorder()
		wrapped.ServeHTTP(rwRec, httptest.NewRequest(http.MethodPut, p, strings.NewReader(`{"nodeId":"tun-rw","k":"v"}`)))
		if rwRec.Code != http.StatusOK || !strings.Contains(rwRec.Body.String(), `"rw"`) {
			t.Fatalf("PUT %s with nodeId=tun-rw failed: %d %s", p, rwRec.Code, rwRec.Body.String())
		}
	}
	if strings.Contains(seenWFBody, "nodeId") || strings.Contains(seenLPSBody, "nodeId") || strings.Contains(seenMPBody, "nodeId") {
		t.Fatalf("expected nodeId stripped before forwarding: wf=%q lps=%q mp=%q", seenWFBody, seenLPSBody, seenMPBody)
	}

	// 6. /gateway/diagnostics/logs: ?node=local works in Headless=true; ?node=tun-ro works over tunnel even on ReadOnly.
	recLogLocal := httptest.NewRecorder()
	wrapped.ServeHTTP(recLogLocal, httptest.NewRequest(http.MethodGet, "/gateway/diagnostics/logs?node=local", nil))
	if recLogLocal.Code != http.StatusOK || !strings.Contains(recLogLocal.Body.String(), "hub-local") {
		t.Fatalf("diagnostics/logs?node=local in headless failed: %d %s", recLogLocal.Code, recLogLocal.Body.String())
	}
	recLogRO := httptest.NewRecorder()
	wrapped.ServeHTTP(recLogRO, httptest.NewRequest(http.MethodGet, "/gateway/diagnostics/logs?node=tun-ro", nil))
	if recLogRO.Code != http.StatusOK || !strings.Contains(recLogRO.Body.String(), "log-ro") {
		t.Fatalf("diagnostics/logs?node=tun-ro failed: %d %s", recLogRO.Code, recLogRO.Body.String())
	}

	// 7. /gateway/cascade/proceed/dismiss: ReadOnly 403, remote 2xx invokes Hub Notifier.OnCascadeAlertCleared & bumps events.
	recDisRO := httptest.NewRecorder()
	wrapped.ServeHTTP(recDisRO, httptest.NewRequest(http.MethodPost, "/gateway/cascade/proceed/dismiss?node=tun-ro", strings.NewReader(`{"cascadeId":"cid-ro","totalSteps":7}`)))
	if recDisRO.Code != http.StatusForbidden {
		t.Fatalf("proceed/dismiss on ReadOnly expected 403, got %d", recDisRO.Code)
	}
	revBefore := h.events.currentRev()
	recDisRW := httptest.NewRecorder()
	wrapped.ServeHTTP(recDisRW, httptest.NewRequest(http.MethodPost, "/gateway/cascade/proceed/dismiss", strings.NewReader(`{"cascadeId":"cid-rw","totalSteps":7}`)))
	if recDisRW.Code != http.StatusOK || h.events.currentRev() <= revBefore {
		t.Fatalf("proceed/dismiss on tun-rw failed or did not bump events: code=%d rev=%d->%d", recDisRW.Code, revBefore, h.events.currentRev())
	}
	select {
	case p := <-sender.ch:
		if p.CascadeID != "cid-rw" || p.Category != "dismiss_approval" {
			t.Fatalf("unexpected dismiss push payload: %+v", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("expected Hub Notifier.OnCascadeAlertCleared to emit dismiss_approval push")
	}

	// 8. GetCascadeTrajectorySteps & /gateway/cascade/star
	recSteps := httptest.NewRecorder()
	wrapped.ServeHTTP(recSteps, httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectorySteps", strings.NewReader(`{"cascadeId":"cid-ro"}`)))
	if recSteps.Code != http.StatusOK {
		t.Fatalf("GetCascadeTrajectorySteps on ReadOnly failed: %d", recSteps.Code)
	}
	recStarRO := httptest.NewRecorder()
	wrapped.ServeHTTP(recStarRO, httptest.NewRequest(http.MethodPost, "/gateway/cascade/star?mgy_node=tun-ro", strings.NewReader(`{"cascadeId":"cid-ro","starred":true}`)))
	if recStarRO.Code != http.StatusForbidden {
		t.Fatalf("cascade/star?mgy_node=tun-ro expected 403, got %d", recStarRO.Code)
	}
	recStarRW := httptest.NewRecorder()
	wrapped.ServeHTTP(recStarRW, httptest.NewRequest(http.MethodPost, "/gateway/cascade/star", strings.NewReader(`{"cascadeId":"cid-rw","starred":true}`)))
	if recStarRW.Code != http.StatusOK || !seenStarred {
		t.Fatalf("cascade/star on tun-rw failed: %d", recStarRW.Code)
	}

	// 9. /gateway/worktree/pr: DenyPaths via cascade workspace cache AND remote GetCascadeTrajectory fallback; allowed path on tun-rw -> 200.
	h.indexCascade("cid-rw-secret", "tun-rw")
	h.ext.indexCascadeWorkspaces("cid-rw-secret", "file:///Users/secret/private-repo")
	recPRDeny := httptest.NewRecorder()
	wrapped.ServeHTTP(recPRDeny, httptest.NewRequest(http.MethodPost, "/gateway/worktree/pr", strings.NewReader(`{"cascadeId":"cid-rw-secret","title":"x"}`)))
	if recPRDeny.Code != http.StatusForbidden {
		t.Fatalf("worktree/pr on denied workspace expected 403, got %d (%s)", recPRDeny.Code, recPRDeny.Body.String())
	}
	h.indexCascade("cid-rw-uncached", "tun-rw")
	recPRUncached := httptest.NewRecorder()
	wrapped.ServeHTTP(recPRUncached, httptest.NewRequest(http.MethodPost, "/gateway/worktree/pr", strings.NewReader(`{"cascadeId":"cid-rw-uncached","title":"x"}`)))
	if recPRUncached.Code != http.StatusForbidden {
		t.Fatalf("worktree/pr on uncached denied workspace expected 403, got %d (%s)", recPRUncached.Code, recPRUncached.Body.String())
	}
	recPROK := httptest.NewRecorder()
	wrapped.ServeHTTP(recPROK, httptest.NewRequest(http.MethodPost, "/gateway/worktree/pr", strings.NewReader(`{"cascadeId":"cid-rw","title":"ok"}`)))
	if recPROK.Code != http.StatusOK {
		t.Fatalf("worktree/pr on allowed workspace failed: %d %s", recPROK.Code, recPROK.Body.String())
	}

	// 10. /gateway/artifacts/snapshots: POST allowed on ReadOnly, strips ?mgy_node= & [nodeID], checks DenyPaths.
	recSnapPost := httptest.NewRecorder()
	wrapped.ServeHTTP(recSnapPost, httptest.NewRequest(http.MethodPost, "/gateway/artifacts/snapshots", strings.NewReader(`{"cascadeId":"cid-rw","artifactUri":"file:///Users/ok/plan.md?mgy_node=tun-rw"}`)))
	if recSnapPost.Code != http.StatusOK || seenSnapURI != "file:///Users/ok/plan.md" {
		t.Fatalf("POST artifacts/snapshots failed: code=%d seenURI=%q body=%s", recSnapPost.Code, seenSnapURI, recSnapPost.Body.String())
	}
	recSnapGet := httptest.NewRecorder()
	wrapped.ServeHTTP(recSnapGet, httptest.NewRequest(http.MethodGet, "/gateway/artifacts/snapshots?cascadeId=cid-rw&artifactUri="+url.QueryEscape(EncodeNodePath("tun-rw", "/Users/ok/spec.md")), nil))
	if recSnapGet.Code != http.StatusOK || seenSnapQuery != "/Users/ok/spec.md" {
		t.Fatalf("GET artifacts/snapshots failed: code=%d seenQuery=%q", recSnapGet.Code, seenSnapQuery)
	}
	recSnapDeny := httptest.NewRecorder()
	wrapped.ServeHTTP(recSnapDeny, httptest.NewRequest(http.MethodPost, "/gateway/artifacts/snapshots", strings.NewReader(`{"cascadeId":"cid-rw","artifactUri":"file:///Users/secret/key.txt"}`)))
	if recSnapDeny.Code != http.StatusForbidden {
		t.Fatalf("POST artifacts/snapshots on denied path expected 403, got %d", recSnapDeny.Code)
	}

	// 11. /gateway/desktop/{update,changelog,update/apply}
	recDeskUpd := httptest.NewRecorder()
	wrapped.ServeHTTP(recDeskUpd, httptest.NewRequest(http.MethodGet, "/gateway/desktop/update", nil))
	if recDeskUpd.Code != http.StatusOK || !strings.Contains(recDeskUpd.Body.String(), `"ro"`) {
		t.Fatalf("GET desktop/update expected -readonly-default tun-ro, got %d %s", recDeskUpd.Code, recDeskUpd.Body.String())
	}
	recDeskChg := httptest.NewRecorder()
	wrapped.ServeHTTP(recDeskChg, httptest.NewRequest(http.MethodPost, "/gateway/desktop/changelog", strings.NewReader(`{"version":"1.3.0"}`)))
	if recDeskChg.Code != http.StatusOK || !strings.Contains(recDeskChg.Body.String(), `"ro"`) {
		t.Fatalf("POST desktop/changelog expected allowed on ReadOnly -readonly-default, got %d %s", recDeskChg.Code, recDeskChg.Body.String())
	}
	recDeskAppRO := httptest.NewRecorder()
	wrapped.ServeHTTP(recDeskAppRO, httptest.NewRequest(http.MethodPost, "/gateway/desktop/update/apply?node=tun-ro", strings.NewReader(`{"confirm":true}`)))
	if recDeskAppRO.Code != http.StatusForbidden {
		t.Fatalf("POST desktop/update/apply?node=tun-ro expected 403, got %d", recDeskAppRO.Code)
	}
	recDeskAppRW := httptest.NewRecorder()
	wrapped.ServeHTTP(recDeskAppRW, httptest.NewRequest(http.MethodPost, "/gateway/desktop/update/apply", strings.NewReader(`{"confirm":true}`)))
	if recDeskAppRW.Code != http.StatusOK || !seenDesktopApp {
		t.Fatalf("POST desktop/update/apply on -write-default failed: %d", recDeskAppRW.Code)
	}

	// 12. Explicit ?node=unknown / headless ?node=local fail closed, and ?node=tun-rw enforces DenyPaths.
	recUnk := httptest.NewRecorder()
	wrapped.ServeHTTP(recUnk, httptest.NewRequest(http.MethodPost, "/gateway/cascade/star?node=unknown-xyz", strings.NewReader(`{"cascadeId":"cid-rw"}`)))
	if recUnk.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown explicit ?node=, got %d", recUnk.Code)
	}
	recHeadlessLocal := httptest.NewRecorder()
	wrapped.ServeHTTP(recHeadlessLocal, httptest.NewRequest(http.MethodPost, "/gateway/cascade/star?node=local", strings.NewReader(`{"cascadeId":"cid-rw"}`)))
	if recHeadlessLocal.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on ?node=local in headless mode, got %d", recHeadlessLocal.Code)
	}
	recDenyParam := httptest.NewRecorder()
	wrapped.ServeHTTP(recDenyParam, httptest.NewRequest(http.MethodPost, "/gateway/cascade/star?node=tun-rw", strings.NewReader(`{"cascadeId":"cid-rw","workspaceUri":"file:///Users/secret/x"}`)))
	if recDenyParam.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on ?node=tun-rw with denied workspaceUri, got %d", recDenyParam.Code)
	}

	// 13. Headless Hub with only ReadOnly nodes rejects unscoped /gateway/ai-assist/prefs broadcast with 403.
	roOnlyHub, err := NewHub(Options{
		HubName:          "RO-Only-Hub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "ro-sec",
		StaticNodes:      []string{"ro-1=" + roSrv.URL},
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub roOnlyHub: %v", err)
	}
	defer roOnlyHub.Stop()
	ro1Cfg, _ := roOnlyHub.store.GetNode("ro-1")
	ro1Cfg.ReadOnly = true
	_, _ = roOnlyHub.store.UpsertNode(ro1Cfg)
	roOnlyHandler := roOnlyHub.WrapHandler(http.NotFoundHandler())
	recROBroadcast := httptest.NewRecorder()
	roOnlyHandler.ServeHTTP(recROBroadcast, httptest.NewRequest(http.MethodPost, "/gateway/ai-assist/prefs", strings.NewReader(`{"titleTranslateEnabled":true}`)))
	if recROBroadcast.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when headless broadcast has only ReadOnly nodes, got %d (%s)", recROBroadcast.Code, recROBroadcast.Body.String())
	}
}

func TestSixUniqueFeaturesGaps(t *testing.T) {
	// 1. PassiveStandalone shouldUseTunnel() == false even with UseTunnel=true & remote HubURL.
	passiveAgent, err := NewNodeAgent(NodeAgentOptions{
		DataDir:           t.TempDir(),
		NodeName:          "PassiveNode",
		HubURL:            "https://hub.example.com",
		UseTunnel:         true,
		PassiveStandalone: true,
		DisableDiscovery:  true,
	})
	if err != nil {
		t.Fatalf("NewNodeAgent passive: %v", err)
	}
	if passiveAgent.IsTunnelEnabled() {
		t.Fatalf("expected PassiveStandalone IsTunnelEnabled() == false")
	}

	// 2. DecodeNodePath negative cases + EncodeNodePath local passthrough.
	if got := EncodeNodePath(LocalNodeID, "/Users/a/proj"); got != "/Users/a/proj" {
		t.Fatalf("expected local EncodeNodePath passthrough, got %q", got)
	}
	for _, bad := range []string{"/plain/path", "/p []", "/p [a/b]", `/p [a\b]`, "/p [a b]", " [NodeA]"} {
		if _, _, ok := DecodeNodePath(bad); ok {
			t.Fatalf("expected DecodeNodePath(%q) to return ok=false", bad)
		}
	}

	// 3. Layer-2 routes + clone stripping + 1s hub_routes.json debounce flush without Stop() + -readonly-default / -write-default.
	var cloneTarget, cloneParent, cloneDest string
	wsUp := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}

	makeL2Srv := func(tag string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/gateway/status":
				writeJSON(w, http.StatusOK, proxy.GatewayStatus{Status: "connected", GatewayName: tag})
			case "/gateway/terminal/create":
				writeJSON(w, http.StatusOK, map[string]any{"id": "term-" + tag})
			case "/gateway/terminal/close":
				writeJSON(w, http.StatusOK, map[string]any{"closed": true, "node": tag})
			case "/gateway/terminal/stream":
				c, err := wsUp.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer c.Close()
				_ = c.WriteMessage(websocket.TextMessage, []byte("term:"+tag))
			case "/gateway/automations/create":
				writeJSON(w, http.StatusOK, map[string]any{"sidecarId": "auto-" + tag})
			case "/gateway/automations/delete", "/gateway/automations/update", "/gateway/automations/logs":
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": tag, "path": r.URL.Path})
			case "/gateway/projects/clone":
				var m map[string]any
				_ = json.NewDecoder(r.Body).Decode(&m)
				cloneTarget, _ = m["targetDir"].(string)
				cloneParent, _ = m["parentDir"].(string)
				cloneDest, _ = m["destDir"].(string)
				writeJSON(w, http.StatusOK, map[string]any{"jobId": "job-strip-1"})
			case "/gateway/projects/clone/cancel":
				writeJSON(w, http.StatusOK, map[string]any{"cancelled": true, "node": tag})
			case "/gateway/fs/mkdir":
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": tag})
			case "/gateway/sidecar-ui/sticky/index.html":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("sticky:" + tag))
			default:
				http.NotFound(w, r)
			}
		}))
	}
	roSrv := makeL2Srv("ro")
	defer roSrv.Close()
	rwSrv := makeL2Srv("rw")
	defer rwSrv.Close()

	hubDir := t.TempDir()
	h, err := NewHub(Options{
		HubName:          "L2-Hub",
		Headless:         true,
		DataDir:          hubDir,
		Secret:           "l2-sec",
		StaticNodes:      []string{"node-ro=" + roSrv.URL, "node-rw=" + rwSrv.URL},
		DisableDiscovery: true,
		ReadOnlyDefault:  "node-ro",
		WriteDefault:     "node-rw",
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()
	roCfg, _ := h.store.GetNode("node-ro")
	roCfg.ReadOnly = true
	_, _ = h.store.UpsertNode(roCfg)

	wrapped := h.WrapHandler(http.NotFoundHandler())
	hubSrv := httptest.NewServer(wrapped)
	defer hubSrv.Close()

	// -readonly-default vs -write-default split check
	if n, use := h.pickTargetForAction(false); !use || n.ID != "node-ro" {
		t.Fatalf("expected ReadOnlyDefault=node-ro for read action, got %+v (%v)", n, use)
	}
	if n, use := h.pickTargetForAction(true); !use || n.ID != "node-rw" {
		t.Fatalf("expected WriteDefault=node-rw for write action, got %+v (%v)", n, use)
	}

	// Terminal create + stream WS + close
	recTC := httptest.NewRecorder()
	wrapped.ServeHTTP(recTC, httptest.NewRequest(http.MethodPost, "/gateway/terminal/create", strings.NewReader(`{}`)))
	if recTC.Code != http.StatusOK || !strings.Contains(recTC.Body.String(), "term-rw") {
		t.Fatalf("terminal/create failed: %d %s", recTC.Code, recTC.Body.String())
	}
	wsTerm, _, err := websocket.DefaultDialer.Dial(strings.Replace(hubSrv.URL, "http://", "ws://", 1)+"/gateway/terminal/stream?terminalId=term-rw", nil)
	if err != nil {
		t.Fatalf("terminal/stream WS dial: %v", err)
	}
	_, termMsg, err := wsTerm.ReadMessage()
	wsTerm.Close()
	if err != nil || string(termMsg) != "term:rw" {
		t.Fatalf("terminal/stream WS msg=%q err=%v", string(termMsg), err)
	}
	recTClose := httptest.NewRecorder()
	wrapped.ServeHTTP(recTClose, httptest.NewRequest(http.MethodPost, "/gateway/terminal/close", strings.NewReader(`{"terminalId":"term-rw"}`)))
	if recTClose.Code != http.StatusOK {
		t.Fatalf("terminal/close failed: %d", recTClose.Code)
	}

	// Automations create/update/logs/delete
	recAC := httptest.NewRecorder()
	wrapped.ServeHTTP(recAC, httptest.NewRequest(http.MethodPost, "/gateway/automations/create", strings.NewReader(`{}`)))
	if recAC.Code != http.StatusOK {
		t.Fatalf("automations/create failed: %d", recAC.Code)
	}
	for _, ap := range []string{"/gateway/automations/update", "/gateway/automations/logs", "/gateway/automations/delete"} {
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, ap, strings.NewReader(`{"sidecarId":"auto-rw"}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s failed: %d %s", ap, rec.Code, rec.Body.String())
		}
	}

	// Sidecar UI mgy_sidecar_node cookie stickiness
	recSC1 := httptest.NewRecorder()
	wrapped.ServeHTTP(recSC1, httptest.NewRequest(http.MethodGet, "/gateway/sidecar-ui/sticky/index.html?node=node-rw", nil))
	if recSC1.Code != http.StatusOK || recSC1.Body.String() != "sticky:rw" {
		t.Fatalf("sidecar-ui initial failed: %d %s", recSC1.Code, recSC1.Body.String())
	}
	var stickyCookie *http.Cookie
	for _, ck := range recSC1.Result().Cookies() {
		if ck.Name == "mgy_sidecar_node" {
			stickyCookie = ck
		}
	}
	if stickyCookie == nil || stickyCookie.Value != "node-rw" {
		t.Fatalf("expected mgy_sidecar_node=node-rw cookie, got %+v", stickyCookie)
	}
	reqSC2 := httptest.NewRequest(http.MethodGet, "/gateway/sidecar-ui/sticky/index.html", nil)
	reqSC2.AddCookie(stickyCookie)
	recSC2 := httptest.NewRecorder()
	wrapped.ServeHTTP(recSC2, reqSC2)
	if recSC2.Code != http.StatusOK || recSC2.Body.String() != "sticky:rw" {
		t.Fatalf("sidecar-ui cookie stickiness failed: %d %s", recSC2.Code, recSC2.Body.String())
	}

	// /projects/clone stripping targetDir/parentDir/destDir + /projects/clone/cancel + /fs/mkdir 200 happy path
	cloneBody := fmt.Sprintf(`{"targetDir":%q,"parentDir":%q,"destDir":%q}`,
		EncodeNodePath("node-rw", "/u/t"), EncodeNodePath("node-rw", "/u/p"), EncodeNodePath("node-rw", "/u/d"))
	recClone := httptest.NewRecorder()
	wrapped.ServeHTTP(recClone, httptest.NewRequest(http.MethodPost, "/gateway/projects/clone", strings.NewReader(cloneBody)))
	if recClone.Code != http.StatusOK || cloneTarget != "/u/t" || cloneParent != "/u/p" || cloneDest != "/u/d" {
		t.Fatalf("clone stripping failed: code=%d t=%q p=%q d=%q", recClone.Code, cloneTarget, cloneParent, cloneDest)
	}
	recCancel := httptest.NewRecorder()
	wrapped.ServeHTTP(recCancel, httptest.NewRequest(http.MethodPost, "/gateway/projects/clone/cancel", strings.NewReader(`{"jobId":"job-strip-1"}`)))
	if recCancel.Code != http.StatusOK {
		t.Fatalf("projects/clone/cancel failed: %d", recCancel.Code)
	}
	recMkdir := httptest.NewRecorder()
	wrapped.ServeHTTP(recMkdir, httptest.NewRequest(http.MethodPost, "/gateway/fs/mkdir", strings.NewReader(`{"nodeId":"node-rw","parentPath":"/tmp","name":"ok"}`)))
	if recMkdir.Code != http.StatusOK {
		t.Fatalf("fs/mkdir 200 happy path failed: %d %s", recMkdir.Code, recMkdir.Body.String())
	}

	// hub_routes.json 1s debounce flush WITHOUT calling Stop().
	routesFile := filepath.Join(hubDir, hubRoutesFilename)
	deadline := time.Now().Add(2500 * time.Millisecond)
	flushed := false
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(routesFile); err == nil && strings.Contains(string(data), "term-rw") && strings.Contains(string(data), "auto-rw") {
			flushed = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !flushed {
		t.Fatalf("expected hub_routes.json 1s debounced auto-flush without Stop()")
	}

	// 4. Reverse-proxy hostcheck :80/:443 normalization & MULTIGRAVITY_ALLOWED_ORIGINS / ALLOWED_ORIGINS.
	t.Setenv("MULTIGRAVITY_ALLOWED_ORIGINS", "https://hub.example.com:443,http://lan-proxy.example.com:80")
	t.Setenv("ALLOWED_ORIGINS", "https://alt.example.com")

	rProxy := httptest.NewRequest(http.MethodPost, "/gateway/status", nil)
	rProxy.Host = "127.0.0.1:58900"
	rProxy.Header.Set("Origin", "https://hub.example.com")
	if !auth.ImplicitTrustRequestOK(rProxy) || !auth.CookieWriteCSRFOK(rProxy) || !auth.CookieWSOriginOK(rProxy) {
		t.Fatalf("expected :443 normalized MULTIGRAVITY_ALLOWED_ORIGINS match in auth/hostcheck")
	}
	rAlt := httptest.NewRequest(http.MethodGet, "/gateway/events", nil)
	rAlt.Host = "127.0.0.1:58900"
	rAlt.Header.Set("Origin", "https://alt.example.com:443")
	if !auth.CookieWSOriginOK(rAlt) || !proxy.IsAllowedOrigin("https://alt.example.com:443", "127.0.0.1:58900") {
		t.Fatalf("expected :443 normalized ALLOWED_ORIGINS match in CookieWSOriginOK & proxy.IsAllowedOrigin")
	}
	rHTTP80 := httptest.NewRequest(http.MethodPost, "/gateway/status", nil)
	rHTTP80.Host = "127.0.0.1:58900"
	rHTTP80.Header.Set("Origin", "http://lan-proxy.example.com")
	if !auth.CookieWriteCSRFOK(rHTTP80) || !proxy.IsAllowedOrigin("http://lan-proxy.example.com", "127.0.0.1:58900") {
		t.Fatalf("expected :80 normalized origin match")
	}

	// 5. PushRedact=true with PushRedactKeepLabel=false (default) omits gateway label in Subtitle.
	t.Setenv("MGY_PUSH_REDACT", "1")
	t.Setenv("MGY_PUSH_REDACT_KEEP_LABEL", "")
	defCfg := config.GetNotificationConfig()
	if defCfg.PushRedactKeepLabel {
		t.Fatalf("expected PushRedactKeepLabel=false by default")
	}
	var apnsMu sync.Mutex
	var apnsCaptured []notifier.APNsRelayAlertRequest
	apnsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req notifier.APNsRelayAlertRequest
		if json.NewDecoder(r.Body).Decode(&req) == nil {
			apnsMu.Lock()
			apnsCaptured = append(apnsCaptured, req)
			apnsMu.Unlock()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))
	defer apnsSrv.Close()
	pushStore, err := notifier.NewPushDeviceStore(filepath.Join(t.TempDir(), "push.json"))
	if err != nil {
		t.Fatalf("NewPushDeviceStore: %v", err)
	}
	enTrue := true
	_ = pushStore.UpsertAlertToken("dev-redact", "ios", strings.Repeat("cd", 32), "production", &enTrue, &enTrue)
	_ = pushStore.UpdateGatewayLabel("dev-redact", &enTrue, "Secret-Workstation")
	n := notifier.NewNotifier(config.NotificationConfig{
		Enabled:             true,
		APNSEnabled:         true,
		APNSRelayURL:        apnsSrv.URL,
		PushRedact:          true,
		PushRedactKeepLabel: false,
	})
	n.SetGatewayIdentity("gw_redact", "Secret-Workstation")
	n.AttachPushStore(pushStore)
	n.AttachAPNsClient(notifier.NewAPNsRelayClient(apnsSrv.URL, pushStore), false)
	_ = n.NotifyAction("cid-secret", "Confidential Title", &proxy.PendingInteraction{
		Type: "run_command", StepIndex: 1, Target: "cat /etc/shadow",
	})
	apnsMu.Lock()
	defer apnsMu.Unlock()
	if len(apnsCaptured) == 0 {
		t.Fatalf("expected captured APNs alert")
	}
	if apnsCaptured[0].Subtitle != "" {
		t.Fatalf("expected Subtitle omitted when PushRedactKeepLabel=false, got %q", apnsCaptured[0].Subtitle)
	}
	if strings.Contains(apnsCaptured[0].Title, "Confidential") || strings.Contains(apnsCaptured[0].Body, "shadow") {
		t.Fatalf("expected sensitive content redacted, got %+v", apnsCaptured[0])
	}
}

func TestExplicitNodeFailClosedAndWorktreePRQueryPolicy(t *testing.T) {
	var mu sync.Mutex
	rwHits := 0
	roHits := 0
	prHits := 0
	var seenQueries []string

	rwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		rwHits++
		seenQueries = append(seenQueries, r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		switch r.URL.Path {
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSON(w, http.StatusOK, map[string]any{
				"trajectorySummaries": map[string]any{
					"cid-deny-query": map[string]any{
						"trajectoryMetadata": map[string]any{
							"workspaceUris": []string{"file:///secret/repo/sub"},
						},
					},
					"cid-allow-query": map[string]any{
						"trajectoryMetadata": map[string]any{
							"workspaceUris": []string{"file:///ok/repo"},
						},
					},
				},
			})
		case "/gateway/worktree/pr":
			mu.Lock()
			prHits++
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "query": r.URL.RawQuery})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": r.URL.Path, "query": r.URL.RawQuery})
		}
	}))
	defer rwSrv.Close()

	roSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		roHits++
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": "ro"})
	}))
	defer roSrv.Close()

	disSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("disabled node must never be contacted: %s", r.URL.Path)
	}))
	defer disSrv.Close()

	h, err := NewHub(Options{
		HubName:          "FailClosedHub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-fc",
		StaticNodes:      []string{"ro-node=" + roSrv.URL, "rw-node=" + rwSrv.URL, "disabled-node=" + disSrv.URL},
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	roCfg, _ := h.store.GetNode("ro-node")
	roCfg.ReadOnly = true
	_, _ = h.store.UpsertNode(roCfg)

	rwCfg, _ := h.store.GetNode("rw-node")
	rwCfg.DenyPaths = []string{"/secret/repo"}
	_, _ = h.store.UpsertNode(rwCfg)

	disCfg, _ := h.store.GetNode("disabled-node")
	disCfg.Enabled = false
	_, _ = h.store.UpsertNode(disCfg)

	h.indexCascade("cid-deny-query", "rw-node")
	h.indexCascade("cid-allow-query", "rw-node")
	wrapped := h.WrapHandler(http.NotFoundHandler())

	// 1. Bug 1 regression: POST /gateway/worktree/pr?cascadeId=<denied-cid> with {} (cold cascadeWorkspaces cache) -> 403 and never hits remote /gateway/worktree/pr.
	recPRDeny := httptest.NewRecorder()
	wrapped.ServeHTTP(recPRDeny, httptest.NewRequest(http.MethodPost, "/gateway/worktree/pr?cascadeId=cid-deny-query", strings.NewReader(`{}`)))
	if recPRDeny.Code != http.StatusForbidden {
		t.Fatalf("worktree/pr?cascadeId=cid-deny-query expected 403, got %d (%s)", recPRDeny.Code, recPRDeny.Body.String())
	}
	mu.Lock()
	if prHits != 0 {
		mu.Unlock()
		t.Fatalf("expected 0 remote /gateway/worktree/pr hits on denied query cascadeId, got %d", prHits)
	}
	mu.Unlock()

	// Allowed query cascadeId succeeds.
	recPROK := httptest.NewRecorder()
	wrapped.ServeHTTP(recPROK, httptest.NewRequest(http.MethodPost, "/gateway/worktree/pr?cascadeId=cid-allow-query", strings.NewReader(`{}`)))
	if recPROK.Code != http.StatusOK {
		t.Fatalf("worktree/pr?cascadeId=cid-allow-query expected 200, got %d (%s)", recPROK.Code, recPROK.Body.String())
	}

	// 2. Bug 2 regression: explicit ?node=unknown-node, ?node=disabled-node, and headless ?node=local fail closed (never fall back to rw-node or ro-node).
	beforeHits := func() (int, int) {
		mu.Lock()
		defer mu.Unlock()
		return rwHits, roHits
	}

	failClosedCases := []struct {
		name       string
		method     string
		target     string
		body       string
		wantStatus int
	}{
		{"worktree/pr unknown", http.MethodPost, "/gateway/worktree/pr?node=unknown-node", `{}`, http.StatusNotFound},
		{"worktree/pr disabled", http.MethodPost, "/gateway/worktree/pr?node=disabled-node", `{}`, http.StatusForbidden},
		{"worktree/pr headless local", http.MethodPost, "/gateway/worktree/pr?node=local", `{}`, http.StatusNotFound},
		{"worktree/pr nodeId unknown", http.MethodPost, "/gateway/worktree/pr", `{"nodeId":"unknown-node"}`, http.StatusNotFound},
		{"cascade/new unknown", http.MethodPost, "/gateway/cascade/new?node=unknown-node", `{}`, http.StatusNotFound},
		{"cascade/new disabled", http.MethodPost, "/gateway/cascade/new?mgy_node=disabled-node", `{}`, http.StatusForbidden},
		{"cascade/new headless local", http.MethodPost, "/gateway/cascade/new?node=local", `{}`, http.StatusNotFound},
		{"terminal/create unknown", http.MethodPost, "/gateway/terminal/create?node=unknown-node", `{}`, http.StatusNotFound},
		{"terminal/create disabled", http.MethodPost, "/gateway/terminal/create?node=disabled-node", `{}`, http.StatusForbidden},
		{"terminal/create headless local", http.MethodPost, "/gateway/terminal/create?node=local", `{}`, http.StatusNotFound},
		{"terminal/input nodeId unknown", http.MethodPost, "/gateway/terminal/input", `{"nodeId":"unknown-node","input":"ls"}`, http.StatusNotFound},
		{"fs/mkdir unknown", http.MethodPost, "/gateway/fs/mkdir?node=unknown-node", `{"parentPath":"/tmp","name":"x"}`, http.StatusNotFound},
		{"fs/mkdir disabled", http.MethodPost, "/gateway/fs/mkdir?node=disabled-node", `{"parentPath":"/tmp","name":"x"}`, http.StatusForbidden},
		{"fs/mkdir headless local", http.MethodPost, "/gateway/fs/mkdir?node=local", `{"parentPath":"/tmp","name":"x"}`, http.StatusNotFound},
		{"fs/dirs encoded unknown", http.MethodGet, "/gateway/fs/dirs?path=" + url.QueryEscape(EncodeNodePath("unknown-node", "/tmp")), "", http.StatusNotFound},
		{"projects/create unknown", http.MethodPost, "/gateway/projects/create?node=unknown-node", `{"path":"/tmp/p"}`, http.StatusNotFound},
		{"projects/create disabled", http.MethodPost, "/gateway/projects/create?node=disabled-node", `{"path":"/tmp/p"}`, http.StatusForbidden},
		{"projects/create headless local", http.MethodPost, "/gateway/projects/create?node=local", `{"path":"/tmp/p"}`, http.StatusNotFound},
		{"projects/clone unknown", http.MethodPost, "/gateway/projects/clone?node=unknown-node", `{"repoUrl":"https://example.com/a.git"}`, http.StatusNotFound},
		{"projects/clone/status unknown", http.MethodGet, "/gateway/projects/clone/status?node=unknown-node&jobId=j1", "", http.StatusNotFound},
		{"automations/create unknown", http.MethodPost, "/gateway/automations/create?node=unknown-node", `{}`, http.StatusNotFound},
		{"sidecar-ui unknown", http.MethodGet, "/gateway/sidecar-ui/demo/?node=unknown-node", "", http.StatusNotFound},
		{"subagent/stop unknown", http.MethodPost, "/gateway/subagent/stop?node=unknown-node", `{"cascadeId":"c1"}`, http.StatusNotFound},
		{"artifacts/snapshots body mgy_node unknown", http.MethodPost, "/gateway/artifacts/snapshots", `{"artifactUri":"file:///tmp/a?mgy_node=unknown-node"}`, http.StatusNotFound},
		{"artifacts/snapshots body mgy_node disabled", http.MethodPost, "/gateway/artifacts/snapshots", `{"artifactUri":"file:///tmp/a?mgy_node=disabled-node"}`, http.StatusForbidden},
		{"artifacts/snapshots body mgy_node local", http.MethodPost, "/gateway/artifacts/snapshots", `{"artifactUri":"file:///tmp/a?mgy_node=local"}`, http.StatusNotFound},
		{"artifacts/snapshots query encoded unknown", http.MethodGet, "/gateway/artifacts/snapshots?artifactUri=" + url.QueryEscape(EncodeNodePath("unknown-node", "/tmp/a")), "", http.StatusNotFound},
	}

	for _, tc := range failClosedCases {
		t.Run(tc.name, func(t *testing.T) {
			rwBefore, roBefore := beforeHits()
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			req := httptest.NewRequest(tc.method, tc.target, body)
			rec := httptest.NewRecorder()
			wrapped.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("%s: expected status %d, got %d (%s)", tc.name, tc.wantStatus, rec.Code, rec.Body.String())
			}
			rwAfter, roAfter := beforeHits()
			if rwAfter != rwBefore || roAfter != roBefore {
				t.Fatalf("%s: expected 0 fallback hits (rw %d->%d, ro %d->%d)", tc.name, rwBefore, rwAfter, roBefore, roAfter)
			}
		})
	}

	// 3. Reviewer Minor Finding 1: verify ?node= / ?mgy_node= are stripped on forwarded handleWorkspaceOrCreationRoute and Layer-2 routes.
	mu.Lock()
	seenQueries = nil
	mu.Unlock()

	stripCases := []struct {
		method string
		target string
		body   string
	}{
		{http.MethodPost, "/gateway/worktree/pr?node=rw-node&keep=1", `{"title":"pr"}`},
		{http.MethodPost, "/gateway/cascade/new?mgy_node=rw-node&foo=bar", `{}`},
		{http.MethodPost, "/gateway/terminal/create?node=rw-node&cols=80", `{}`},
		{http.MethodPost, "/gateway/projects/create?mgy_node=rw-node", `{"path":"/ok/proj"}`},
	}
	for _, sc := range stripCases {
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(sc.method, sc.target, strings.NewReader(sc.body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s failed: %d (%s)", sc.target, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	gotQueries := append([]string(nil), seenQueries...)
	mu.Unlock()
	if len(gotQueries) != len(stripCases) {
		t.Fatalf("expected %d forwarded calls, got %d (%v)", len(stripCases), len(gotQueries), gotQueries)
	}
	for _, qStr := range gotQueries {
		if strings.Contains(qStr, "node=") || strings.Contains(qStr, "mgy_node=") {
			t.Fatalf("expected node/mgy_node query params stripped before forwarding, got %q", qStr)
		}
	}
}

func TestIteration3PolicyCanonicalizationDecoyAndNodeIdPrecedence(t *testing.T) {
	var mu sync.Mutex
	rwHits := 0
	prHits := 0
	fsHits := 0
	cascadeNewHits := 0
	snapHits := 0
	var lastCascadeNewBody string

	rwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		rwHits++
		mu.Unlock()
		switch r.URL.Path {
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSON(w, http.StatusOK, map[string]any{
				"trajectorySummaries": map[string]any{
					"cid-deny-cold-decoy": map[string]any{
						"trajectoryMetadata": map[string]any{
							"workspaceUris": []string{"file:///secret/repo/decoy"},
						},
					},
					"cid-allow": map[string]any{
						"trajectoryMetadata": map[string]any{
							"workspaceUris": []string{"file:///ok/repo"},
						},
					},
				},
			})
		case "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory":
			var req struct {
				CascadeID string `json:"cascadeId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.CascadeID == "cid-deny-hidden-decoy" {
				writeJSON(w, http.StatusOK, map[string]any{
					"trajectory": map[string]any{
						"metadata": map[string]any{
							"workspaces": []any{
								map[string]any{"workspaceFolderAbsoluteUri": "file:///secret/repo/hidden"},
							},
						},
					},
				})
				return
			}
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		case "/gateway/worktree/pr":
			mu.Lock()
			prHits++
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": "rw-node"})
		case "/gateway/fs/mkdir", "/gateway/fs/dirs":
			mu.Lock()
			fsHits++
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": r.URL.Path})
		case "/gateway/cascade/new":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			cascadeNewHits++
			lastCascadeNewBody = string(b)
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cascadeId": "new-c1"})
		case "/gateway/artifacts/snapshots":
			mu.Lock()
			snapHits++
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": r.URL.Path})
		}
	}))
	defer rwSrv.Close()

	h, err := NewHub(Options{
		HubName:          "PolicyTestHub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-i3",
		StaticNodes:      []string{"rw-node=" + rwSrv.URL},
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	rwCfg, _ := h.store.GetNode("rw-node")
	rwCfg.DenyPaths = []string{"/secret/repo", "/ok/../secret/unclean"}
	_, _ = h.store.UpsertNode(rwCfg)

	// Warm cascadeIndex & projectIDIndex while keeping cascadeWorkspaces cache cold.
	h.indexCascade("cid-deny-cold-decoy", "rw-node")
	h.indexCascade("cid-deny-hidden-decoy", "rw-node")
	h.indexCascade("cid-allow", "rw-node")
	h.indexProjectID("proj-rw", "rw-node")
	wrapped := h.WrapHandler(http.NotFoundHandler())

	// 1. Worktree PR decoy workspaceUri bypass regressions (cold cascadeWorkspaces cache).
	prCases := []struct {
		name   string
		target string
		body   string
		want   int
		wantPR int
	}{
		{
			name:   "cold decoy workspaceUri via GetAllCascadeTrajectories",
			target: "/gateway/worktree/pr",
			body:   `{"cascadeId":"cid-deny-cold-decoy","workspaceUri":"file:///ok/repo"}`,
			want:   http.StatusForbidden,
			wantPR: 0,
		},
		{
			name:   "cold decoy workspaceUri via GetCascadeTrajectory",
			target: "/gateway/worktree/pr",
			body:   `{"cascadeId":"cid-deny-hidden-decoy","workspaceUri":"file:///ok/repo"}`,
			want:   http.StatusForbidden,
			wantPR: 0,
		},
		{
			name:   "query allow cid smuggled with body deny cid",
			target: "/gateway/worktree/pr?cascadeId=cid-allow",
			body:   `{"cascadeId":"cid-deny-cold-decoy","workspaceUri":"file:///ok/repo"}`,
			want:   http.StatusForbidden,
			wantPR: 0,
		},
		{
			name:   "allowed cid with allowed workspaceUri succeeds",
			target: "/gateway/worktree/pr",
			body:   `{"cascadeId":"cid-allow","workspaceUri":"file:///ok/repo"}`,
			want:   http.StatusOK,
			wantPR: 1,
		},
	}
	for _, tc := range prCases {
		t.Run("worktree_pr/"+tc.name, func(t *testing.T) {
			mu.Lock()
			prBefore := prHits
			mu.Unlock()
			rec := httptest.NewRecorder()
			wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.body)))
			if rec.Code != tc.want {
				t.Fatalf("expected %d, got %d (%s)", tc.want, rec.Code, rec.Body.String())
			}
			mu.Lock()
			prDelta := prHits - prBefore
			mu.Unlock()
			if prDelta != tc.wantPR {
				t.Fatalf("expected prHits delta %d, got %d", tc.wantPR, prDelta)
			}
		})
	}

	// 2. Lexical canonicalization & fs/mkdir parentPath+name join regressions.
	fsCases := []struct {
		name     string
		method   string
		target   string
		body     string
		want     int
		wantHits int
	}{
		{"mkdir dotdot traversal", http.MethodPost, "/gateway/fs/mkdir?node=rw-node", `{"parentPath":"/ok/../secret/repo","name":"x"}`, http.StatusForbidden, 0},
		{"mkdir dot segment", http.MethodPost, "/gateway/fs/mkdir?node=rw-node", `{"parentPath":"/secret/./repo","name":"x"}`, http.StatusForbidden, 0},
		{"mkdir double slash", http.MethodPost, "/gateway/fs/mkdir?node=rw-node", `{"parentPath":"/secret//repo","name":"x"}`, http.StatusForbidden, 0},
		{"mkdir parent+name join", http.MethodPost, "/gateway/fs/mkdir?node=rw-node", `{"parentPath":"/secret","name":"repo"}`, http.StatusForbidden, 0},
		{"mkdir name traversal", http.MethodPost, "/gateway/fs/mkdir?node=rw-node", `{"parentPath":"/ok","name":"../secret/repo"}`, http.StatusForbidden, 0},
		{"mkdir unclean DenyPaths entry", http.MethodPost, "/gateway/fs/mkdir?node=rw-node", `{"parentPath":"/secret/unclean","name":"sub"}`, http.StatusForbidden, 0},
		{"fs/dirs dotdot traversal", http.MethodGet, "/gateway/fs/dirs?node=rw-node&path=/ok/../secret/repo", "", http.StatusForbidden, 0},
		{"mkdir allowed path", http.MethodPost, "/gateway/fs/mkdir?node=rw-node", `{"parentPath":"/ok/sub","name":"x"}`, http.StatusOK, 1},
	}
	for _, tc := range fsCases {
		t.Run("fs/"+tc.name, func(t *testing.T) {
			mu.Lock()
			fsBefore := fsHits
			mu.Unlock()
			var rdr io.Reader
			if tc.body != "" {
				rdr = strings.NewReader(tc.body)
			}
			rec := httptest.NewRecorder()
			wrapped.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, rdr))
			if rec.Code != tc.want {
				t.Fatalf("expected %d, got %d (%s)", tc.want, rec.Code, rec.Body.String())
			}
			mu.Lock()
			fsDelta := fsHits - fsBefore
			mu.Unlock()
			if fsDelta != tc.wantHits {
				t.Fatalf("expected fsHits delta %d, got %d", tc.wantHits, fsDelta)
			}
		})
	}

	// 3. Explicit nodeId & URI hint precedence over implicit projectId index in handleWorkspaceOrCreationRoute.
	t.Run("cascade_new/projectId_plus_unknown_nodeId", func(t *testing.T) {
		mu.Lock()
		before := cascadeNewHits
		mu.Unlock()
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/cascade/new?projectId=proj-rw", strings.NewReader(`{"nodeId":"unknown-node"}`)))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d (%s)", rec.Code, rec.Body.String())
		}
		mu.Lock()
		delta := cascadeNewHits - before
		mu.Unlock()
		if delta != 0 {
			t.Fatalf("expected 0 upstream cascade/new hits, got %d", delta)
		}
	})

	t.Run("cascade_new/projectId_plus_unknown_uri_hint", func(t *testing.T) {
		mu.Lock()
		before := cascadeNewHits
		mu.Unlock()
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/cascade/new?projectId=proj-rw", strings.NewReader(`{"workspaceUri":"file:///ok?mgy_node=unknown-node"}`)))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d (%s)", rec.Code, rec.Body.String())
		}
		mu.Lock()
		delta := cascadeNewHits - before
		mu.Unlock()
		if delta != 0 {
			t.Fatalf("expected 0 upstream cascade/new hits, got %d", delta)
		}
	})

	t.Run("cascade_new/projectId_plus_valid_nodeId_strips_nodeId", func(t *testing.T) {
		mu.Lock()
		before := cascadeNewHits
		lastCascadeNewBody = ""
		mu.Unlock()
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/cascade/new?projectId=proj-rw", strings.NewReader(`{"nodeId":"rw-node","workspaceUri":"file:///ok/proj"}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
		}
		mu.Lock()
		delta := cascadeNewHits - before
		bodyStr := lastCascadeNewBody
		mu.Unlock()
		if delta != 1 {
			t.Fatalf("expected 1 upstream cascade/new hit, got %d", delta)
		}
		if strings.Contains(bodyStr, "nodeId") {
			t.Fatalf("expected nodeId stripped from forwarded body, got %s", bodyStr)
		}
	})

	// 4. Reviewer Iter 2 Minor Observation: artifacts/snapshots valid cascadeId + unknown URI hint fails closed.
	t.Run("artifacts_snapshots/valid_cascadeId_unknown_uri_hint", func(t *testing.T) {
		mu.Lock()
		before := snapHits
		mu.Unlock()
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/artifacts/snapshots", strings.NewReader(`{"cascadeId":"cid-allow","artifactUri":"file:///ok/plan.md?mgy_node=unknown-node"}`)))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d (%s)", rec.Code, rec.Body.String())
		}
		mu.Lock()
		delta := snapHits - before
		mu.Unlock()
		if delta != 0 {
			t.Fatalf("expected 0 upstream artifacts/snapshots hits, got %d", delta)
		}
	})
}

func TestIteration4CloneParentDirUriAndGitRepoPathDenyPaths(t *testing.T) {
	var mu sync.Mutex
	cloneHits := 0
	gitHits := 0
	var lastCloneBody string

	rwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSON(w, http.StatusOK, map[string]any{
				"trajectorySummaries": map[string]any{
					"cid-deny-cold": map[string]any{
						"trajectoryMetadata": map[string]any{
							"workspaceUris": []string{"file:///secret/repo/sub"},
						},
					},
					"cid-allow": map[string]any{
						"trajectoryMetadata": map[string]any{
							"workspaceUris": []string{"file:///ok/repo"},
						},
					},
				},
			})
		case "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory":
			var req struct {
				CascadeID string `json:"cascadeId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.CascadeID == "cid-deny-hidden" {
				writeJSON(w, http.StatusOK, map[string]any{
					"trajectory": map[string]any{
						"metadata": map[string]any{
							"workspaces": []any{
								map[string]any{"workspaceFolderAbsoluteUri": "file:///secret/repo/hidden"},
							},
						},
					},
				})
				return
			}
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		case "/gateway/projects/clone":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			cloneHits++
			lastCloneBody = string(b)
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "jobId": "job-iter4"})
		case "/gateway/git/checkout", "/gateway/git/discard", "/gateway/git/branches", "/gateway/git/status", "/gateway/git/commit", "/gateway/git/push":
			mu.Lock()
			gitHits++
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": r.URL.Path})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": r.URL.Path})
		}
	}))
	defer rwSrv.Close()

	h, err := NewHub(Options{
		HubName:          "DenyPathTestHub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-i4",
		StaticNodes:      []string{"rw-node=" + rwSrv.URL},
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	rwCfg, _ := h.store.GetNode("rw-node")
	rwCfg.DenyPaths = []string{"/secret/repo"}
	_, _ = h.store.UpsertNode(rwCfg)

	// Warm cascadeIndex while keeping cascadeWorkspaces cold.
	h.indexCascade("cid-deny-cold", "rw-node")
	h.indexCascade("cid-deny-hidden", "rw-node")
	h.indexCascade("cid-allow", "rw-node")
	wrapped := h.WrapHandler(http.NotFoundHandler())

	// 1. /gateway/projects/clone DenyPaths & URI hint regressions.
	cloneCases := []struct {
		name      string
		target    string
		body      string
		want      int
		wantHits  int
		stripHint bool
	}{
		{
			name:     "parentDirUri denied directly",
			target:   "/gateway/projects/clone?node=rw-node",
			body:     `{"repoSlug":"owner/repo","parentDirUri":"file:///secret/repo"}`,
			want:     http.StatusForbidden,
			wantHits: 0,
		},
		{
			name:     "parentDir + folderName joined into denied path",
			target:   "/gateway/projects/clone?node=rw-node",
			body:     `{"repoSlug":"owner/repo","parentDir":"/secret","folderName":"repo"}`,
			want:     http.StatusForbidden,
			wantHits: 0,
		},
		{
			name:     "parentDir + default repoSlug name joined into denied path",
			target:   "/gateway/projects/clone?node=rw-node",
			body:     `{"repoSlug":"owner/repo","parentDir":"/secret"}`,
			want:     http.StatusForbidden,
			wantHits: 0,
		},
		{
			name:     "parentDir + default repoUrl .git name joined into denied path",
			target:   "/gateway/projects/clone?node=rw-node",
			body:     `{"repoUrl":"https://github.com/owner/repo.git","parentDir":"/secret"}`,
			want:     http.StatusForbidden,
			wantHits: 0,
		},
		{
			name:     "parentDirUri + default repoSlug name joined into denied path",
			target:   "/gateway/projects/clone?node=rw-node",
			body:     `{"repoSlug":"owner/repo","parentDirUri":"file:///secret"}`,
			want:     http.StatusForbidden,
			wantHits: 0,
		},
		{
			name:     "parentDirUri with unknown mgy_node hint fails closed 404",
			target:   "/gateway/projects/clone",
			body:     `{"repoSlug":"owner/repo","parentDirUri":"file:///ok/dir?mgy_node=unknown-node"}`,
			want:     http.StatusNotFound,
			wantHits: 0,
		},
		{
			name:     "parentDirUri with denied path and rw-node mgy_node hint fails closed 403",
			target:   "/gateway/projects/clone",
			body:     `{"repoSlug":"owner/repo","parentDirUri":"file:///secret/repo?mgy_node=rw-node"}`,
			want:     http.StatusForbidden,
			wantHits: 0,
		},
		{
			name:      "allowed parentDirUri with valid mgy_node hint forwards and strips hint",
			target:    "/gateway/projects/clone",
			body:      `{"repoSlug":"owner/repo","parentDirUri":"file:///ok/dir?mgy_node=rw-node"}`,
			want:      http.StatusOK,
			wantHits:  1,
			stripHint: true,
		},
	}
	for _, tc := range cloneCases {
		t.Run("clone/"+tc.name, func(t *testing.T) {
			mu.Lock()
			before := cloneHits
			lastCloneBody = ""
			mu.Unlock()
			rec := httptest.NewRecorder()
			wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.body)))
			if rec.Code != tc.want {
				t.Fatalf("expected %d, got %d (%s)", tc.want, rec.Code, rec.Body.String())
			}
			mu.Lock()
			delta := cloneHits - before
			forwarded := lastCloneBody
			mu.Unlock()
			if delta != tc.wantHits {
				t.Fatalf("expected cloneHits delta %d, got %d", tc.wantHits, delta)
			}
			if tc.stripHint && strings.Contains(forwarded, "mgy_node") {
				t.Fatalf("expected mgy_node stripped from forwarded clone body, got %s", forwarded)
			}
		})
	}

	// 2. /gateway/git/* repoPath & cold cascadeWorkspaces DenyPaths regressions.
	gitCases := []struct {
		name     string
		target   string
		body     string
		want     int
		wantHits int
	}{
		{
			name:     "git/checkout denied repoPath",
			target:   "/gateway/git/checkout?node=rw-node",
			body:     `{"repoPath":"/secret/repo","branch":"main"}`,
			want:     http.StatusForbidden,
			wantHits: 0,
		},
		{
			name:     "git/discard denied repoPath",
			target:   "/gateway/git/discard?node=rw-node",
			body:     `{"repoPath":"/secret/repo","path":"secret.txt"}`,
			want:     http.StatusForbidden,
			wantHits: 0,
		},
		{
			name:     "git/branches denied repoPath",
			target:   "/gateway/git/branches?node=rw-node",
			body:     `{"repoPath":"/secret/repo"}`,
			want:     http.StatusForbidden,
			wantHits: 0,
		},
		{
			name:     "git/status cold cascadeWorkspaces denied via GetAllCascadeTrajectories",
			target:   "/gateway/git/status",
			body:     `{"cascadeId":"cid-deny-cold"}`,
			want:     http.StatusForbidden,
			wantHits: 0,
		},
		{
			name:     "git/status cold cascadeWorkspaces denied via GetCascadeTrajectory",
			target:   "/gateway/git/status",
			body:     `{"cascadeId":"cid-deny-hidden"}`,
			want:     http.StatusForbidden,
			wantHits: 0,
		},
		{
			name:     "git/commit cold cascadeWorkspaces with decoy workspaceUri denied",
			target:   "/gateway/git/commit",
			body:     `{"cascadeId":"cid-deny-cold","workspaceUri":"file:///ok/repo","message":"x"}`,
			want:     http.StatusForbidden,
			wantHits: 0,
		},
		{
			name:     "git/branches allowed repoPath succeeds",
			target:   "/gateway/git/branches?node=rw-node",
			body:     `{"repoPath":"/ok/repo"}`,
			want:     http.StatusOK,
			wantHits: 1,
		},
		{
			name:     "git/status allowed cascadeId succeeds",
			target:   "/gateway/git/status",
			body:     `{"cascadeId":"cid-allow"}`,
			want:     http.StatusOK,
			wantHits: 1,
		},
	}
	for _, tc := range gitCases {
		t.Run("git/"+tc.name, func(t *testing.T) {
			mu.Lock()
			before := gitHits
			mu.Unlock()
			rec := httptest.NewRecorder()
			wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.body)))
			if rec.Code != tc.want {
				t.Fatalf("expected %d, got %d (%s)", tc.want, rec.Code, rec.Body.String())
			}
			mu.Lock()
			delta := gitHits - before
			mu.Unlock()
			if delta != tc.wantHits {
				t.Fatalf("expected gitHits delta %d, got %d", tc.wantHits, delta)
			}
		})
	}
}

func TestCascadeFailClosedAndTunnelProbeTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Fail-closed verification on non-headless Hub with stub localMux + LAN node + disabled node.
	var lanHits atomic.Int32
	var lanDelay atomic.Int64 // nanoseconds for GetAllCascadeTrajectories / GetCascadeTrajectory

	lanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSON(w, http.StatusOK, proxy.GatewayStatus{Status: "connected", GatewayName: "LAN-Node"})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			if d := time.Duration(lanDelay.Load()); d > 0 {
				select {
				case <-time.After(d):
				case <-r.Context().Done():
					return
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"trajectorySummaries": map[string]any{
					"cid-lan-known": map[string]any{"summary": "LAN Chat"},
				},
			})
		case "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory":
			if d := time.Duration(lanDelay.Load()); d > 0 {
				select {
				case <-time.After(d):
				case <-r.Context().Done():
					return
				}
			}
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["cascadeId"] == "cid-lan-known" {
				writeJSON(w, http.StatusOK, map[string]any{"trajectory": map[string]any{"cascadeId": "cid-lan-known"}})
				return
			}
			http.NotFound(w, r)
		default:
			lanHits.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": "lan"})
		}
	}))
	defer lanSrv.Close()

	disSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("disabled node must never receive request: %s", r.URL.Path)
	}))
	defer disSrv.Close()

	// Stub localMux that returns {"source":"local-hub"} for GetCascadeTrajectory (must NOT false-positive probeLocalCascade).
	var localHits atomic.Int32
	localMux := http.NewServeMux()
	localMux.HandleFunc("/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"trajectorySummaries": map[string]any{
				"cid-local-real": map[string]any{"summary": "Local Real"},
			},
		})
	})
	localMux.HandleFunc("/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["cascadeId"] == "cid-local-subagent" {
			writeJSON(w, http.StatusOK, map[string]any{"trajectory": map[string]any{"cascadeId": "cid-local-subagent"}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"source": "local-hub"})
	})
	localMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		localHits.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": "local"})
	})

	h, err := NewHub(Options{
		HubName:          "Bug3-Hub",
		Headless:         false,
		DataDir:          t.TempDir(),
		Secret:           "sec-bug3",
		StaticNodes:      []string{"lan-1=" + lanSrv.URL, "dis-1=" + disSrv.URL},
		DisableDiscovery: true,
		ProbeTimeout:     400 * time.Millisecond,
		ListTimeout:      800 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	disCfg, _ := h.store.GetNode("dis-1")
	disCfg.Enabled = false
	_, _ = h.store.UpsertNode(disCfg)

	wrapped := h.WrapHandler(localMux)

	// Unfound explicit cascadeId / parentCascadeId MUST fail closed (404) and NEVER reach local or lan-1.
	missingCases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"SendUserCascadeMessage", http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", `{"cascadeId":"cid-missing-999","items":[{"text":"hi"}]}`},
		{"messages", http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-missing-999", ``},
		{"btw/start", http.MethodPost, "/gateway/btw/start", `{"parentCascadeId":"cid-missing-999","question":"why?"}`},
		{"btw/reply", http.MethodPost, "/gateway/btw/reply", `{"cascadeId":"cid-missing-999","message":"more"}`},
		{"btw/list", http.MethodGet, "/gateway/btw/list?cascadeId=cid-missing-999", ``},
		{"cascade/fork", http.MethodPost, "/gateway/cascade/fork", `{"cascadeId":"cid-missing-999"}`},
		{"subagent/stop", http.MethodPost, "/gateway/subagent/stop", `{"conversationId":"cid-missing-999"}`},
		{"artifacts/snapshots", http.MethodGet, "/gateway/artifacts/snapshots?cascadeId=cid-missing-999", ``},
	}
	for _, tc := range missingCases {
		beforeLocal := localHits.Load()
		beforeLAN := lanHits.Load()
		rec := httptest.NewRecorder()
		var bodyReader io.Reader
		if tc.body != "" {
			bodyReader = strings.NewReader(tc.body)
		}
		wrapped.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, bodyReader))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s unfound cascadeId expected 404, got %d (%s)", tc.name, rec.Code, rec.Body.String())
		}
		if localHits.Load() != beforeLocal || lanHits.Load() != beforeLAN {
			t.Fatalf("%s unfound cascadeId leaked to local (%d->%d) or lan (%d->%d)", tc.name, beforeLocal, localHits.Load(), beforeLAN, lanHits.Load())
		}
	}

	// Local real summary & local hidden subagent still resolve via probeLocalCascade.
	recLocSub := httptest.NewRecorder()
	wrapped.ServeHTTP(recLocSub, httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-local-subagent", nil))
	if recLocSub.Code != http.StatusOK {
		t.Fatalf("expected local hidden subagent to resolve 200, got %d (%s)", recLocSub.Code, recLocSub.Body.String())
	}

	// Indexed cascade on disabled node -> 403; deleted node -> 404.
	h.indexCascade("cid-on-disabled", "dis-1")
	recDis := httptest.NewRecorder()
	wrapped.ServeHTTP(recDis, httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-on-disabled", nil))
	if recDis.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for indexed cascade on disabled node, got %d (%s)", recDis.Code, recDis.Body.String())
	}

	h.indexCascade("cid-on-deleted", "deleted-node-id")
	recDel := httptest.NewRecorder()
	wrapped.ServeHTTP(recDel, httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-on-deleted", nil))
	if recDel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for indexed cascade on deleted node, got %d (%s)", recDel.Code, recDel.Body.String())
	}

	// Preserve ?node= / ?mgy_node= explicit overrides (valid -> 200, unknown -> 404, disabled -> 403).
	recOvLAN := httptest.NewRecorder()
	wrapped.ServeHTTP(recOvLAN, httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?node=lan-1&cascadeId=cid-override", nil))
	if recOvLAN.Code != http.StatusOK {
		t.Fatalf("expected 200 for ?node=lan-1 override, got %d (%s)", recOvLAN.Code, recOvLAN.Body.String())
	}
	recOvUnk := httptest.NewRecorder()
	wrapped.ServeHTTP(recOvUnk, httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?mgy_node=missing", nil))
	if recOvUnk.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for ?mgy_node=missing, got %d", recOvUnk.Code)
	}
	recOvDis := httptest.NewRecorder()
	wrapped.ServeHTTP(recOvDis, httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?mgy_node=dis-1", nil))
	if recOvDis.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for ?mgy_node=dis-1, got %d", recOvDis.Code)
	}

	// 2. Headless Hub + real reverse WSS/yamux tunnel with >1.7s probe latency (2.1s) + slow LAN fast-fail + disconnected tunnel 503.
	var tunDelay atomic.Int64
	tunNodeMux := http.NewServeMux()
	tunNodeMux.HandleFunc("/gateway/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, proxy.GatewayStatus{Status: "connected", GatewayName: "TunNode"})
	})
	tunNodeMux.HandleFunc("/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", func(w http.ResponseWriter, r *http.Request) {
		if d := time.Duration(tunDelay.Load()); d > 0 {
			select {
			case <-time.After(d):
			case <-r.Context().Done():
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"trajectorySummaries": map[string]any{
				"cid-tun-slow": map[string]any{"summary": "Slow Tunnel Chat"},
			},
		})
	})
	tunNodeMux.HandleFunc("/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", func(w http.ResponseWriter, r *http.Request) {
		if d := time.Duration(tunDelay.Load()); d > 0 {
			select {
			case <-time.After(d):
			case <-r.Context().Done():
				return
			}
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["cascadeId"] == "sub-tun-slow" {
			writeJSON(w, http.StatusOK, map[string]any{"trajectory": map[string]any{"cascadeId": "sub-tun-slow"}})
			return
		}
		http.NotFound(w, r)
	})
	tunNodeMux.HandleFunc("/gateway/cascade/messages", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"node": "tun", "cascadeId": r.URL.Query().Get("cascadeId")})
	})

	hlHub, err := NewHub(Options{
		HubName:          "HL-Tun-Hub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-hl-tun",
		StaticNodes:      []string{"lan-1=" + lanSrv.URL},
		DisableDiscovery: true,
		ProbeTimeout:     800 * time.Millisecond,
		ListTimeout:      1500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewHub headless: %v", err)
	}
	defer hlHub.Stop()

	// Headless ?node=local and indexed local cascade must fail closed 404.
	hlHub.indexCascade("cid-stale-local", LocalNodeID)
	hlWrapped := hlHub.WrapHandler(http.NotFoundHandler())
	recHLStale := httptest.NewRecorder()
	hlWrapped.ServeHTTP(recHLStale, httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-stale-local", nil))
	if recHLStale.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for local cascade in headless hub, got %d (%s)", recHLStale.Code, recHLStale.Body.String())
	}

	hlSrv := httptest.NewServer(hlWrapped)
	defer hlSrv.Close()
	tunNodeSrv := httptest.NewServer(tunNodeMux)
	defer tunNodeSrv.Close()

	nodeDataDir := t.TempDir()
	agent, err := NewNodeAgent(NodeAgentOptions{
		DataDir:          nodeDataDir,
		NodeName:         "TunSlowNode",
		DisableDiscovery: true,
		HubURL:           hlSrv.URL,
		HubSecret:        "sec-hl-tun",
		UseTunnel:        true,
		LocalTarget:      strings.TrimPrefix(tunNodeSrv.URL, "http://"),
	})
	if err != nil {
		t.Fatalf("NewNodeAgent: %v", err)
	}
	agentCtx, agentCancel := context.WithCancel(ctx)
	defer agentCancel()
	agent.Start(agentCtx)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if hlHub.tunnels.IsConnected(agent.NodeID()) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !hlHub.tunnels.IsConnected(agent.NodeID()) {
		t.Fatalf("tunnel node did not connect")
	}

	// Inject 2.1s delay (> DefaultProbeTimeout 800ms and > h.probeClient.Timeout 1.0s / 1.7s) on tunnel node.
	tunDelay.Store(int64(2100 * time.Millisecond))

	// Both refreshCascadeIndexQuick AND probeHiddenCascadeNode must succeed over 2.1s tunnel latency.
	recTunList := httptest.NewRecorder()
	hlWrapped.ServeHTTP(recTunList, httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-tun-slow", nil))
	if recTunList.Code != http.StatusOK {
		t.Fatalf("expected 200 via refreshCascadeIndexQuick over 2.1s tunnel delay, got %d (%s)", recTunList.Code, recTunList.Body.String())
	}

	recTunSub := httptest.NewRecorder()
	hlWrapped.ServeHTTP(recTunSub, httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", strings.NewReader(`{"cascadeId":"sub-tun-slow"}`)))
	if recTunSub.Code != http.StatusOK {
		t.Fatalf("expected 200 via probeHiddenCascadeNode over 2.1s tunnel delay, got %d (%s)", recTunSub.Code, recTunSub.Body.String())
	}

	// Slow LAN node (5.0s) with missing cascade must still fast-fail at LAN timeout (800ms + 1600ms = 2.4s < 3.0s) when tunnel responds fast.
	tunDelay.Store(0)
	lanDelay.Store(int64(5000 * time.Millisecond))
	start := time.Now()
	recLANFastFail := httptest.NewRecorder()
	hlWrapped.ServeHTTP(recLANFastFail, httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-nowhere-fastfail", nil))
	elapsed := time.Since(start)
	lanDelay.Store(0)
	if recLANFastFail.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing cascade during slow LAN, got %d", recLANFastFail.Code)
	}
	if elapsed >= 3000*time.Millisecond {
		t.Fatalf("expected LAN probe fast-fail (<3.0s vs 5.0s delay), took %v", elapsed)
	}

	// Disconnect tunnel node -> indexed cascade on tunnel node must fast-fail with 503.
	agentCancel()
	discDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(discDeadline) {
		if !hlHub.tunnels.IsConnected(agent.NodeID()) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	startDisc := time.Now()
	recDisc := httptest.NewRecorder()
	hlWrapped.ServeHTTP(recDisc, httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-tun-slow", nil))
	if recDisc.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when tunnel node disconnected, got %d (%s)", recDisc.Code, recDisc.Body.String())
	}
	if time.Since(startDisc) > 300*time.Millisecond {
		t.Fatalf("expected disconnected tunnel fast-fail (<300ms), took %v", time.Since(startDisc))
	}
}

func TestBtwRoutingReplicationBackfillAndLocalIndex(t *testing.T) {
	hubInbox := filepath.Join(t.TempDir(), "hub-btw-inbox")
	t.Setenv("MGY_INBOX_DIR", hubInbox)
	t.Setenv("HOME", t.TempDir())

	// Remote node tracks attachment uploads, /btw/reply payload, and /btw/list responses.
	var mu sync.Mutex
	var remoteUploadedName string
	var remoteUploadedBytes []byte
	var remoteReplyBody map[string]any
	var remoteStatusHits int
	var remoteProbeHits int

	remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/attachments":
			rawName := r.Header.Get("X-File-Name")
			if unescaped, err := url.PathUnescape(rawName); err == nil {
				rawName = unescaped
			}
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			remoteUploadedName = rawName
			remoteUploadedBytes = b
			mu.Unlock()
			writeJSON(w, http.StatusOK, proxy.Attachment{
				ID:   "rem-btw-att-1",
				Name: rawName,
				Path: "/remote/inbox/replicated-" + rawName,
				Size: int64(len(b)),
			})
		case "/gateway/btw/reply":
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			mu.Lock()
			remoteReplyBody = m
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cascadeId": m["cascadeId"]})
		case "/gateway/btw/list":
			cid := r.URL.Query().Get("cascadeId")
			if cid == "parent-empty" {
				writeJSON(w, http.StatusOK, map[string]any{"parentCascadeId": "parent-empty", "items": []any{}})
				return
			}
			if cid == "parent-badjson" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("{not-valid-json"))
				return
			}
			w.Header().Set("X-Btw-Header", "remote-kept")
			writeJSON(w, http.StatusOK, map[string]any{
				"parentCascadeId": cid,
				"items": []map[string]any{
					{"cascadeId": "side-r1", "parentCascadeId": cid},
					{"cascade_id": "side-r2"},
					{"cascadeId": ""},
				},
			})
		case "/gateway/btw/status":
			mu.Lock()
			remoteStatusHits++
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"status": "done", "cascadeId": r.URL.Query().Get("cascadeId")})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories",
			"/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory":
			mu.Lock()
			remoteProbeHits++
			mu.Unlock()
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer remoteSrv.Close()

	// Local proxy handles /api/v1/attachments and local /btw/* + /cascade/fork + DeleteCascadeTrajectory.
	localProxy := proxy.NewProxy(&stubInspector{healthy: true, port: 44444})
	localMux := http.NewServeMux()
	localMux.HandleFunc("POST /api/v1/attachments", localProxy.HandleAttachmentUpload)
	localMux.HandleFunc("/gateway/btw/start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Local-Test", "btw-start")
		writeJSON(w, http.StatusOK, map[string]any{"cascadeId": "side-local-1", "parentCascadeId": "parent-local"})
	})
	localMux.HandleFunc("/gateway/cascade/fork", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Local-Test", "fork")
		writeJSON(w, http.StatusOK, map[string]any{"cascadeId": "fork-local-1"})
	})
	localMux.HandleFunc("/gateway/btw/list", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Local-Test", "btw-list")
		writeJSON(w, http.StatusOK, map[string]any{
			"parentCascadeId": "parent-local",
			"items": []map[string]any{
				{"cascadeId": "side-local-listed-1"},
				{"cascadeId": "side-local-listed-2"},
			},
		})
	})
	localMux.HandleFunc("/gateway/btw/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"node": "local", "cascadeId": r.URL.Query().Get("cascadeId")})
	})
	localMux.HandleFunc("/api/exa.language_server_pb.LanguageServerService/DeleteCascadeTrajectory", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Local-Test", "deleted")
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
	})

	h, err := NewHub(Options{
		HubName:          "Bug4-Hub",
		Headless:         false,
		DataDir:          t.TempDir(),
		Secret:           "sec-bug4",
		StaticNodes:      []string{"node-r=" + remoteSrv.URL},
		DisableDiscovery: true,
		Inspector:        &stubInspector{healthy: true, port: 44444},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	h.indexCascade("parent-r", "node-r")
	h.indexCascade("parent-empty", "node-r")
	h.indexCascade("parent-badjson", "node-r")
	h.indexCascade("parent-local", LocalNodeID)
	wrapped := h.WrapHandler(localMux)

	// 1. Upload Hub attachment and send /gateway/btw/reply referencing it to remote side-question.
	fileBytes := []byte("btw-reply-attachment-payload")
	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/attachments", bytes.NewReader(fileBytes))
	upReq.Header.Set("X-File-Name", "diag.log")
	upRec := httptest.NewRecorder()
	wrapped.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusOK {
		t.Fatalf("attachment upload failed: %d %s", upRec.Code, upRec.Body.String())
	}
	var hubAtt proxy.Attachment
	_ = json.Unmarshal(upRec.Body.Bytes(), &hubAtt)

	// 2. Remote GET /gateway/btw/list?cascadeId=parent-r backfills side-r1 & side-r2 without BumpEvents or probing.
	recList := httptest.NewRecorder()
	wrapped.ServeHTTP(recList, httptest.NewRequest(http.MethodGet, "/gateway/btw/list?cascadeId=parent-r", nil))
	if recList.Code != http.StatusOK || recList.Header().Get("X-Btw-Header") != "remote-kept" {
		t.Fatalf("remote btw/list failed: code=%d hdr=%q body=%s", recList.Code, recList.Header().Get("X-Btw-Header"), recList.Body.String())
	}
	for _, cid := range []string{"side-r1", "side-r2"} {
		if nid, ok := h.lookupCascadeNode(cid); !ok || nid != "node-r" {
			t.Fatalf("expected %s backfilled to node-r, got (%q, %v)", cid, nid, ok)
		}
	}

	// Empty items & invalid JSON from /gateway/btw/list must be safe no-ops.
	recEmpty := httptest.NewRecorder()
	wrapped.ServeHTTP(recEmpty, httptest.NewRequest(http.MethodGet, "/gateway/btw/list?cascadeId=parent-empty", nil))
	if recEmpty.Code != http.StatusOK {
		t.Fatalf("empty btw/list expected 200, got %d", recEmpty.Code)
	}
	recBad := httptest.NewRecorder()
	wrapped.ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, "/gateway/btw/list?cascadeId=parent-badjson", nil))
	if recBad.Code != http.StatusOK || recBad.Body.String() != "{not-valid-json" {
		t.Fatalf("invalid json btw/list expected passthrough 200, got %d %q", recBad.Code, recBad.Body.String())
	}

	// Route /gateway/btw/status?cascadeId=side-r1 directly via backfilled index (0 probe hits).
	mu.Lock()
	probesBefore := remoteProbeHits
	mu.Unlock()
	recStat := httptest.NewRecorder()
	wrapped.ServeHTTP(recStat, httptest.NewRequest(http.MethodGet, "/gateway/btw/status?cascadeId=side-r1", nil))
	if recStat.Code != http.StatusOK {
		t.Fatalf("btw/status?cascadeId=side-r1 failed: %d %s", recStat.Code, recStat.Body.String())
	}
	mu.Lock()
	if remoteProbeHits != probesBefore || remoteStatusHits != 1 {
		mu.Unlock()
		t.Fatalf("expected direct index hit with 0 probes (probes %d->%d, statusHits=%d)", probesBefore, remoteProbeHits, remoteStatusHits)
	}
	mu.Unlock()

	// Send /gateway/btw/reply to backfilled side-r1 with attachment -> replicates attachment before forwarding.
	replyPayload, _ := json.Marshal(map[string]any{
		"cascadeId":   "side-r1",
		"attachments": []string{hubAtt.ID},
		"text":        "inspect " + hubAtt.Path,
	})
	recReply := httptest.NewRecorder()
	wrapped.ServeHTTP(recReply, httptest.NewRequest(http.MethodPost, "/gateway/btw/reply", bytes.NewReader(replyPayload)))
	if recReply.Code != http.StatusOK {
		t.Fatalf("btw/reply failed: %d %s", recReply.Code, recReply.Body.String())
	}
	mu.Lock()
	gotName := remoteUploadedName
	gotBytes := string(remoteUploadedBytes)
	gotText, _ := remoteReplyBody["text"].(string)
	mu.Unlock()
	if gotName != "diag.log" || gotBytes != string(fileBytes) || !strings.Contains(gotText, "/remote/inbox/replicated-diag.log") {
		t.Fatalf("expected replicated attachment on btw/reply, got name=%q bytes=%q text=%q", gotName, gotBytes, gotText)
	}

	// 3. Non-headless Hub local parent (!useRemote, both implicit and ?node=local):
	//    /gateway/btw/start, /gateway/cascade/fork, /gateway/btw/list, DeleteCascadeTrajectory update cascadeIndex & preserve headers.
	recLocBtw := httptest.NewRecorder()
	wrapped.ServeHTTP(recLocBtw, httptest.NewRequest(http.MethodPost, "/gateway/btw/start?node=local", strings.NewReader(`{"parentCascadeId":"parent-local","question":"q"}`)))
	if recLocBtw.Code != http.StatusOK || recLocBtw.Header().Get("X-Local-Test") != "btw-start" {
		t.Fatalf("local btw/start failed: code=%d hdr=%q body=%s", recLocBtw.Code, recLocBtw.Header().Get("X-Local-Test"), recLocBtw.Body.String())
	}
	if nid, ok := h.lookupCascadeNode("side-local-1"); !ok || nid != LocalNodeID {
		t.Fatalf("expected side-local-1 indexed to local, got (%q, %v)", nid, ok)
	}

	recLocFork := httptest.NewRecorder()
	wrapped.ServeHTTP(recLocFork, httptest.NewRequest(http.MethodPost, "/gateway/cascade/fork", strings.NewReader(`{"cascadeId":"parent-local"}`)))
	if recLocFork.Code != http.StatusOK || recLocFork.Header().Get("X-Local-Test") != "fork" {
		t.Fatalf("local cascade/fork failed: code=%d hdr=%q body=%s", recLocFork.Code, recLocFork.Header().Get("X-Local-Test"), recLocFork.Body.String())
	}
	if nid, ok := h.lookupCascadeNode("fork-local-1"); !ok || nid != LocalNodeID {
		t.Fatalf("expected fork-local-1 indexed to local, got (%q, %v)", nid, ok)
	}

	recLocList := httptest.NewRecorder()
	wrapped.ServeHTTP(recLocList, httptest.NewRequest(http.MethodGet, "/gateway/btw/list?cascadeId=parent-local", nil))
	if recLocList.Code != http.StatusOK || recLocList.Header().Get("X-Local-Test") != "btw-list" {
		t.Fatalf("local btw/list failed: code=%d hdr=%q body=%s", recLocList.Code, recLocList.Header().Get("X-Local-Test"), recLocList.Body.String())
	}
	for _, cid := range []string{"side-local-listed-1", "side-local-listed-2"} {
		if nid, ok := h.lookupCascadeNode(cid); !ok || nid != LocalNodeID {
			t.Fatalf("expected %s indexed to local, got (%q, %v)", cid, nid, ok)
		}
	}

	recLocDel := httptest.NewRecorder()
	wrapped.ServeHTTP(recLocDel, httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/DeleteCascadeTrajectory", strings.NewReader(`{"cascadeId":"side-local-1"}`)))
	if recLocDel.Code != http.StatusOK || recLocDel.Header().Get("X-Local-Test") != "deleted" {
		t.Fatalf("local DeleteCascadeTrajectory failed: code=%d hdr=%q body=%s", recLocDel.Code, recLocDel.Header().Get("X-Local-Test"), recLocDel.Body.String())
	}
	if _, ok := h.lookupCascadeNode("side-local-1"); ok {
		t.Fatalf("expected side-local-1 removed from cascadeIndex after local DeleteCascadeTrajectory")
	}
}

func TestSlashCommandsReadOnlyFocusAndAggregation(t *testing.T) {
	if !isReadOnlyHubRPC("/gateway/slash-commands") {
		t.Fatalf("expected isReadOnlyHubRPC(/gateway/slash-commands) == true")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	withDevice := func(req *http.Request, devID string) *http.Request {
		if devID == "" {
			return req
		}
		dctx := context.WithValue(req.Context(), auth.DeviceContextKey, &auth.PairedDevice{
			DeviceID:   devID,
			DeviceName: devID,
			Platform:   "ios",
		})
		return req.WithContext(dctx)
	}

	// Node Alpha (ReadOnly): system + skill-alpha + shared-skill
	var alphaOnline atomic.Bool
	alphaOnline.Store(true)
	var lastAlphaLang, lastAlphaRefresh string
	var alphaMu sync.Mutex

	alphaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSON(w, http.StatusOK, proxy.GatewayStatus{Status: "connected", GatewayName: "Alpha"})
		case "/gateway/slash-commands":
			if !alphaOnline.Load() {
				writeJSONError(w, http.StatusServiceUnavailable, "offline")
				return
			}
			alphaMu.Lock()
			lastAlphaLang = r.Header.Get("Accept-Language")
			lastAlphaRefresh = r.URL.Query().Get("refresh")
			alphaMu.Unlock()
			writeJSON(w, http.StatusOK, proxy.SlashCommandsResponse{
				Commands: []proxy.SlashCommandOption{
					{Name: "plan", Title: "Plan", Description: "Planning mode", Kind: "system", UsageCount: 2},
					{Name: "workflow", Title: "Workflow", Description: "Run workflow", Kind: "system"},
					{Name: "btw", Title: "BTW", Description: "Side question", Kind: "system"},
					{Name: "skill-alpha", Title: "Alpha Tool", Description: "Only on Alpha", Kind: "skill"},
					{Name: "shared-skill", Title: "Shared", Description: "Common tool", Kind: "skill", UsageCount: 1},
				},
			})
		case "/gateway/cascade/messages":
			writeJSON(w, http.StatusOK, map[string]any{"node": "alpha"})
		case "/api/exa.language_server_pb.LanguageServerService/DeleteCascadeTrajectory":
			writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer alphaSrv.Close()

	// Node Beta (ReadWrite): system + skill-beta + shared-skill
	betaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSON(w, http.StatusOK, proxy.GatewayStatus{Status: "connected", GatewayName: "Beta"})
		case "/gateway/slash-commands":
			writeJSON(w, http.StatusOK, proxy.SlashCommandsResponse{
				Commands: []proxy.SlashCommandOption{
					{Name: "plan", Title: "Plan", Description: "Planning mode", Kind: "system", UsageCount: 5},
					{Name: "workflow", Title: "Workflow", Description: "Run workflow", Kind: "system"},
					{Name: "btw", Title: "BTW", Description: "Side question", Kind: "system"},
					{Name: "skill-beta", Title: "Beta Tool", Description: "Only on Beta", Kind: "skill"},
					{Name: "shared-skill", Title: "Shared", Description: "Common tool", Kind: "skill", UsageCount: 7},
				},
			})
		case "/gateway/cascade/new":
			writeJSON(w, http.StatusOK, map[string]any{"cascadeId": "cid-beta-new"})
		case "/gateway/cascade/messages":
			writeJSON(w, http.StatusOK, map[string]any{"node": "beta"})
		case "/api/exa.language_server_pb.LanguageServerService/DeleteCascadeTrajectory":
			writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer betaSrv.Close()

	// Local Hub mock LS
	localMux := http.NewServeMux()
	localMux.HandleFunc("/gateway/slash-commands", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, proxy.SlashCommandsResponse{
			Commands: []proxy.SlashCommandOption{
				{Name: "plan", Title: "Plan", Description: "Planning mode", Kind: "system"},
				{Name: "skill-local", Title: "Local Tool", Description: "Only on Local", Kind: "skill"},
			},
		})
	})
	localMux.HandleFunc("/gateway/cascade/messages", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"node": "local"})
	})

	h, err := NewHub(Options{
		HubName:          "LocalMac",
		Headless:         false,
		DataDir:          t.TempDir(),
		Secret:           "sec-bug5",
		StaticNodes:      []string{"alpha=" + alphaSrv.URL, "beta=" + betaSrv.URL},
		ReadOnlyDefault:  "alpha",
		WriteDefault:     "beta",
		DisableDiscovery: true,
		Inspector:        &stubInspector{healthy: true, port: 44444},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	alphaCfg, _ := h.store.GetNode("alpha")
	alphaCfg.Name = "Alpha"
	alphaCfg.ReadOnly = true
	_, _ = h.store.UpsertNode(alphaCfg)
	betaCfg, _ := h.store.GetNode("beta")
	betaCfg.Name = "Beta"
	_, _ = h.store.UpsertNode(betaCfg)

	// Tunnel node Gamma for dynamic tunnel focus switching
	tunMux := http.NewServeMux()
	tunMux.HandleFunc("/gateway/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, proxy.GatewayStatus{Status: "connected", GatewayName: "Gamma"})
	})
	tunMux.HandleFunc("/gateway/slash-commands", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, proxy.SlashCommandsResponse{
			Commands: []proxy.SlashCommandOption{
				{Name: "plan", Title: "Plan", Description: "Planning mode", Kind: "system"},
				{Name: "skill-gamma", Title: "Gamma Tool", Description: "Only on Gamma", Kind: "skill"},
			},
		})
	})
	tunMux.HandleFunc("/gateway/cascade/messages", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"node": "gamma"})
	})

	wrapped := h.WrapHandler(localMux)
	hubSrv := httptest.NewServer(wrapped)
	defer hubSrv.Close()
	tunSrv := httptest.NewServer(tunMux)
	defer tunSrv.Close()
	agent, err := NewNodeAgent(NodeAgentOptions{
		DataDir:          t.TempDir(),
		NodeName:         "Gamma",
		DisableDiscovery: true,
		HubURL:           hubSrv.URL,
		HubSecret:        "sec-bug5",
		UseTunnel:        true,
		LocalTarget:      strings.TrimPrefix(tunSrv.URL, "http://"),
	})
	if err != nil {
		t.Fatalf("NewNodeAgent: %v", err)
	}
	agentCtx, agentCancel := context.WithCancel(ctx)
	defer agentCancel()
	agent.Start(agentCtx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if h.tunnels.IsConnected(agent.NodeID()) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !h.tunnels.IsConnected(agent.NodeID()) {
		t.Fatalf("gamma tunnel did not connect")
	}

	h.indexCascade("cid-alpha", "alpha")
	h.indexCascade("cid-beta", "beta")
	h.indexCascade("cid-local", LocalNodeID)
	h.indexCascade("cid-gamma", agent.NodeID())

	// 1. ReadOnly node allows both GET and POST {} /gateway/slash-commands?node=alpha (200).
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		var bodyReader io.Reader
		if method == http.MethodPost {
			bodyReader = strings.NewReader(`{}`)
		}
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(method, "/gateway/slash-commands?node=alpha", bodyReader))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /gateway/slash-commands?node=alpha (ReadOnly) expected 200, got %d (%s)", method, rec.Code, rec.Body.String())
		}
	}

	// 2. Unfocused fresh device receives aggregated commands across LocalMac, Alpha, Beta, Gamma with deduplicated system cmds & node-labeled skills.
	reqAgg := withDevice(httptest.NewRequest(http.MethodPost, "/gateway/slash-commands?refresh=1", strings.NewReader(`{}`)), "dev-fresh")
	reqAgg.Header.Set("Accept-Language", "zh-CN")
	recAgg := httptest.NewRecorder()
	wrapped.ServeHTTP(recAgg, reqAgg)
	if recAgg.Code != http.StatusOK {
		t.Fatalf("unfocused aggregation expected 200, got %d (%s)", recAgg.Code, recAgg.Body.String())
	}
	alphaMu.Lock()
	if lastAlphaLang != "zh-CN" || lastAlphaRefresh != "1" {
		alphaMu.Unlock()
		t.Fatalf("expected Accept-Language & refresh=1 forwarded, got lang=%q refresh=%q", lastAlphaLang, lastAlphaRefresh)
	}
	alphaMu.Unlock()

	var aggResp proxy.SlashCommandsResponse
	if err := json.Unmarshal(recAgg.Body.Bytes(), &aggResp); err != nil {
		t.Fatalf("unmarshal aggResp: %v", err)
	}
	counts := map[string]int{}
	byName := map[string]proxy.SlashCommandOption{}
	for _, c := range aggResp.Commands {
		counts[c.Name]++
		byName[c.Name] = c
	}
	for _, sys := range []string{"plan", "workflow", "btw"} {
		if counts[sys] != 1 {
			t.Fatalf("expected deduplicated %s count=1, got %d", sys, counts[sys])
		}
	}
	if byName["plan"].Description != "Planning mode" {
		t.Fatalf("system command must not get node prefix, got %q", byName["plan"].Description)
	}
	if counts["shared-skill"] != 1 || byName["shared-skill"].Name != "shared-skill" || byName["shared-skill"].UsageCount != 7 {
		t.Fatalf("expected shared-skill deduplicated with Name unchanged and max UsageCount=7, got %+v", byName["shared-skill"])
	}
	if !strings.Contains(byName["shared-skill"].Description, "[Alpha, Beta]") {
		t.Fatalf("expected [Alpha, Beta] label in shared-skill description, got %q", byName["shared-skill"].Description)
	}
	if !strings.Contains(byName["skill-alpha"].Description, "[Alpha]") || !strings.Contains(byName["skill-gamma"].Description, "[Gamma]") || !strings.Contains(byName["skill-local"].Description, "[LocalMac]") {
		t.Fatalf("expected node labels on unique skills, got alpha=%q gamma=%q local=%q", byName["skill-alpha"].Description, byName["skill-gamma"].Description, byName["skill-local"].Description)
	}

	// 3. Multi-device independent focus isolation & unmodified App Store POST {}.
	recInteract1 := httptest.NewRecorder()
	wrapped.ServeHTTP(recInteract1, withDevice(httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-alpha", nil), "dev-1"))
	if recInteract1.Code != http.StatusOK {
		t.Fatalf("dev-1 interact alpha failed: %d", recInteract1.Code)
	}
	// dev-2 creates cascade on Beta via /gateway/cascade/new -> creation focus tee records focus on Beta!
	recInteract2 := httptest.NewRecorder()
	wrapped.ServeHTTP(recInteract2, withDevice(httptest.NewRequest(http.MethodPost, "/gateway/cascade/new?node=beta", strings.NewReader(`{}`)), "dev-2"))
	if recInteract2.Code != http.StatusOK {
		t.Fatalf("dev-2 create on beta failed: %d", recInteract2.Code)
	}

	getDeviceCmds := func(devID string) map[string]proxy.SlashCommandOption {
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, withDevice(httptest.NewRequest(http.MethodPost, "/gateway/slash-commands", strings.NewReader(`{}`)), devID))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /gateway/slash-commands for %s failed: %d (%s)", devID, rec.Code, rec.Body.String())
		}
		var out proxy.SlashCommandsResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		m := map[string]proxy.SlashCommandOption{}
		for _, c := range out.Commands {
			m[c.Name] = c
		}
		return m
	}

	m1 := getDeviceCmds("dev-1")
	m2 := getDeviceCmds("dev-2")
	if _, ok := m1["skill-alpha"]; !ok || m1["skill-alpha"].Description != "Only on Alpha" {
		t.Fatalf("dev-1 expected focused Alpha skill-alpha unmodified, got %+v", m1)
	}
	if _, ok := m1["skill-beta"]; ok {
		t.Fatalf("dev-1 must NOT see skill-beta, got %+v", m1)
	}
	if _, ok := m2["skill-beta"]; !ok || m2["skill-beta"].Description != "Only on Beta" {
		t.Fatalf("dev-2 expected focused Beta skill-beta unmodified, got %+v", m2)
	}
	if _, ok := m2["skill-alpha"]; ok {
		t.Fatalf("dev-2 must NOT see skill-alpha, got %+v", m2)
	}

	// Explicit override (?cascadeId=cid-gamma / POST {"nodeId":"beta"}) overrides without clobbering dev-1 focus on Alpha.
	recOv := httptest.NewRecorder()
	wrapped.ServeHTTP(recOv, withDevice(httptest.NewRequest(http.MethodPost, "/gateway/slash-commands", strings.NewReader(`{"cascadeId":"cid-gamma"}`)), "dev-1"))
	if recOv.Code != http.StatusOK || !strings.Contains(recOv.Body.String(), "skill-gamma") || strings.Contains(recOv.Body.String(), "skill-alpha") {
		t.Fatalf("explicit cascadeId override failed: %d %s", recOv.Code, recOv.Body.String())
	}
	if m1After := getDeviceCmds("dev-1"); m1After["skill-alpha"].Name != "skill-alpha" {
		t.Fatalf("expected dev-1 focus preserved on Alpha after override, got %+v", m1After)
	}

	// Invalid explicit cascadeId or unknown ?node= fails closed (404).
	recInv := httptest.NewRecorder()
	wrapped.ServeHTTP(recInv, withDevice(httptest.NewRequest(http.MethodPost, "/gateway/slash-commands", strings.NewReader(`{"cascadeId":"cid-nonexistent"}`)), "dev-1"))
	if recInv.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for invalid cascadeId on /gateway/slash-commands, got %d", recInv.Code)
	}

	// Switch dev-1 focus dynamically: Alpha -> LocalMac -> Gamma -> delete cid-gamma -> fallback to aggregation.
	recSwLoc := httptest.NewRecorder()
	wrapped.ServeHTTP(recSwLoc, withDevice(httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-local", nil), "dev-1"))
	if recSwLoc.Code != http.StatusOK {
		t.Fatalf("switch dev-1 to local failed: %d", recSwLoc.Code)
	}
	if mLoc := getDeviceCmds("dev-1"); mLoc["skill-local"].Name != "skill-local" || mLoc["skill-alpha"].Name != "" {
		t.Fatalf("expected dev-1 switched to local, got %+v", mLoc)
	}

	// Offline focused node gracefully falls back to 200 aggregation without 502!
	wrapped.ServeHTTP(httptest.NewRecorder(), withDevice(httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-alpha", nil), "dev-1"))
	alphaOnline.Store(false)
	recOffFallback := httptest.NewRecorder()
	wrapped.ServeHTTP(recOffFallback, withDevice(httptest.NewRequest(http.MethodGet, "/gateway/slash-commands", nil), "dev-1"))
	if recOffFallback.Code != http.StatusOK || !strings.Contains(recOffFallback.Body.String(), "skill-beta") {
		t.Fatalf("expected graceful 200 fallback when focused Alpha returns 503, got %d %s", recOffFallback.Code, recOffFallback.Body.String())
	}
	alphaOnline.Store(true)

	// DeleteCascadeTrajectory on focused cascade (on ReadWrite node beta) clears dev-1 focus so next call aggregates.
	wrapped.ServeHTTP(httptest.NewRecorder(), withDevice(httptest.NewRequest(http.MethodGet, "/gateway/cascade/messages?cascadeId=cid-beta", nil), "dev-1"))
	recDelFocus := httptest.NewRecorder()
	wrapped.ServeHTTP(recDelFocus, withDevice(httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/DeleteCascadeTrajectory", strings.NewReader(`{"cascadeId":"cid-beta"}`)), "dev-1"))
	if recDelFocus.Code != http.StatusOK {
		t.Fatalf("DeleteCascadeTrajectory failed: %d (%s)", recDelFocus.Code, recDelFocus.Body.String())
	}
	mAfterDel := getDeviceCmds("dev-1")
	if _, ok := mAfterDel["skill-alpha"]; !ok {
		t.Fatalf("expected dev-1 focus cleared after DeleteCascadeTrajectory and aggregated with skill-alpha, got %+v", mAfterDel)
	}

	// DELETE /gateway/hub/nodes/beta clears dev-2 focus on beta and returns 200 aggregated commands.
	delNodeReq := withDevice(httptest.NewRequest(http.MethodDelete, "/gateway/hub/nodes/beta", nil), "admin-local")
	delNodeReq.RemoteAddr = "127.0.0.1:12345"
	recDelNode := httptest.NewRecorder()
	wrapped.ServeHTTP(recDelNode, delNodeReq)
	if recDelNode.Code != http.StatusOK {
		t.Fatalf("DELETE /gateway/hub/nodes/beta failed: %d (%s)", recDelNode.Code, recDelNode.Body.String())
	}
	mAfterNodeDel := getDeviceCmds("dev-2")
	if _, ok := mAfterNodeDel["skill-alpha"]; !ok {
		t.Fatalf("expected dev-2 focus cleared after DELETE node and aggregated with skill-alpha, got %+v", mAfterNodeDel)
	}
	if _, ok := mAfterNodeDel["skill-beta"]; ok {
		t.Fatalf("did not expect deleted beta node skills in aggregated output, got %+v", mAfterNodeDel)
	}

	// Unsupported HTTP method on /gateway/slash-commands returns 405.
	recMethod := httptest.NewRecorder()
	wrapped.ServeHTTP(recMethod, httptest.NewRequest(http.MethodDelete, "/gateway/slash-commands", nil))
	if recMethod.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for DELETE /gateway/slash-commands, got %d", recMethod.Code)
	}
}

func TestBridgeWSForwardsCloseFrameAndTimeout(t *testing.T) {
	modeCh := make(chan string, 1)
	upstreamGotClose := make(chan *websocket.CloseError, 2)
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}

	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSON(w, http.StatusOK, map[string]any{"status": "connected"})
		case "/voice/ws":
			c, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			mode := <-modeCh
			if mode == "upstream_close_4404" {
				_ = c.WriteMessage(websocket.BinaryMessage, []byte("voice-failed-frame"))
				_ = c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4404, "voice_relay_disabled"), time.Now().Add(time.Second))
				return
			}
			for {
				if _, _, err := c.ReadMessage(); err != nil {
					var ce *websocket.CloseError
					if errors.As(err, &ce) {
						upstreamGotClose <- ce
					}
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer nodeSrv.Close()

	h, err := NewHub(Options{
		HubName:          "WSCloseHub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "ws-close-sec",
		StaticNodes:      []string{"n1=" + nodeSrv.URL},
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()
	hubSrv := httptest.NewServer(h.WrapHandler(http.NotFoundHandler()))
	defer hubSrv.Close()
	wsBase := strings.Replace(hubSrv.URL, "http://", "ws://", 1)

	// 1. Upstream 4404 close frame forwarded to client after binary frame.
	modeCh <- "upstream_close_4404"
	c1, _, err := websocket.DefaultDialer.Dial(wsBase+"/voice/ws?node=n1", nil)
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer c1.Close()
	mt, payload, err := c1.ReadMessage()
	if err != nil || mt != websocket.BinaryMessage || string(payload) != "voice-failed-frame" {
		t.Fatalf("expected binary frame first, got mt=%d payload=%q err=%v", mt, string(payload), err)
	}
	_, _, err = c1.ReadMessage()
	var ce *websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != 4404 || ce.Text != "voice_relay_disabled" {
		t.Fatalf("expected forwarded close 4404, got err=%v", err)
	}

	// 2. Client-initiated close frame (including >123B reason truncation) forwarded to upstream.
	modeCh <- "client_close"
	c2, _, err := websocket.DefaultDialer.Dial(wsBase+"/voice/ws?node=n1", nil)
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	longReason := strings.Repeat("x", 150)
	_ = c2.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4001, longReason[:123]), time.Now().Add(time.Second))
	_ = c2.Close()

	select {
	case got := <-upstreamGotClose:
		if got.Code != 4001 {
			t.Fatalf("expected upstream close 4001, got %d (%q)", got.Code, got.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream to receive client close frame")
	}

	// Also verify truncateWSCloseReason enforces <=123 bytes on multi-byte UTF-8.
	utf8Reason := strings.Repeat("你", 50) // 150 bytes
	trunc := truncateWSCloseReason(utf8Reason)
	if len(trunc) > 123 || len(trunc)%3 != 0 {
		t.Fatalf("expected UTF-8 safe <=123 byte truncation, got len=%d", len(trunc))
	}
}

func TestBridgeWSForwardsNon101HTTPRejectionWithoutMarkingOffline(t *testing.T) {
	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSON(w, http.StatusOK, map[string]any{"status": "connected", "antigravity": map[string]any{"connected": true}})
		case "/gateway/terminal/stream":
			if r.URL.Query().Get("terminalId") == "" {
				w.Header().Set("X-Node-Reason", "missing-id")
				http.Error(w, "Missing terminalId", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer nodeSrv.Close()

	// Closed server for resp==nil dial failure test.
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	deadURL := deadSrv.URL
	deadSrv.Close()

	h, err := NewHub(Options{
		HubName:          "WSHTTPErrHub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "ws-http-err",
		StaticNodes:      []string{"live=" + nodeSrv.URL, "dead=" + deadURL},
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()
	h.ProbeAllNodes(context.Background())

	hubSrv := httptest.NewServer(h.WrapHandler(http.NotFoundHandler()))
	defer hubSrv.Close()
	wsBase := strings.Replace(hubSrv.URL, "http://", "ws://", 1)

	_, resp, err := websocket.DefaultDialer.Dial(wsBase+"/gateway/terminal/stream?node=live", nil)
	if err == nil || resp == nil {
		t.Fatalf("expected HTTP 400 handshake error, got err=%v resp=%v", err, resp)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected status 400 preserved (not 502), got %d (%s)", resp.StatusCode, string(bodyBytes))
	}
	if resp.Header.Get("X-Node-Reason") != "missing-id" || !strings.Contains(string(bodyBytes), "Missing terminalId") {
		t.Fatalf("expected upstream header & body preserved, got hdr=%q body=%q", resp.Header.Get("X-Node-Reason"), string(bodyBytes))
	}

	// Node must remain online and healthy after returning HTTP 400.
	st := h.BuildStatusResponse(false)
	var liveOnline bool
	for _, n := range st.Nodes {
		if n.ID == "live" {
			liveOnline = n.Online && n.LastError == ""
		}
	}
	if !liveOnline {
		t.Fatalf("expected live node to stay online after HTTP 400 rejection, got %+v", st.Nodes)
	}

	// Transport/dial failure (resp == nil) still returns 502 Bad Gateway and records LastError.
	_, deadResp, err := websocket.DefaultDialer.Dial(wsBase+"/gateway/terminal/stream?node=dead", nil)
	if err == nil || deadResp == nil {
		t.Fatalf("expected HTTP 502 on dead node, got err=%v resp=%v", err, deadResp)
	}
	_ = deadResp.Body.Close()
	if deadResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on transport dial failure, got %d", deadResp.StatusCode)
	}
	stAfterDead := h.BuildStatusResponse(false)
	var deadErr string
	for _, n := range stAfterDead.Nodes {
		if n.ID == "dead" {
			deadErr = n.LastError
		}
	}
	if deadErr == "" {
		t.Fatalf("expected dead node to record LastError on transport failure, got %+v", stAfterDead.Nodes)
	}
}

func TestWriteDefaultFallbackSkipsReadOnlyAndAllReadOnlyReturns403(t *testing.T) {
	makeNode := func(tag string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/gateway/status":
				writeJSON(w, http.StatusOK, map[string]any{"status": "connected", "antigravity": map[string]any{"connected": true}})
			case "/gateway/terminal/create":
				writeJSON(w, http.StatusOK, map[string]any{"terminalId": "term-" + tag})
			default:
				http.NotFound(w, r)
			}
		}))
	}
	roSrv := makeNode("ro")
	defer roSrv.Close()
	rwSrv := makeNode("rw")
	defer rwSrv.Close()

	// 1. WriteDefault pointing to a ReadOnly node ("a-ro") falls back to writable "b-rw".
	h1, err := NewHub(Options{
		HubName:          "WritableFallbackHub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-wf",
		StaticNodes:      []string{"a-ro=" + roSrv.URL, "b-rw=" + rwSrv.URL},
		WriteDefault:     "a-ro",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub h1: %v", err)
	}
	defer h1.Stop()
	roCfg, _ := h1.store.GetNode("a-ro")
	roCfg.ReadOnly = true
	_, _ = h1.store.UpsertNode(roCfg)
	h1.ProbeAllNodes(context.Background())

	if n, use := h1.pickTargetForAction(true); !use || n.ID != "b-rw" {
		t.Fatalf("expected writable fallback b-rw, got %+v (use=%v)", n, use)
	}
	w1 := h1.WrapHandler(http.NotFoundHandler())
	rec1 := httptest.NewRecorder()
	w1.ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/gateway/terminal/create", strings.NewReader(`{}`)))
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), "term-rw") {
		t.Fatalf("expected unscoped terminal/create to route to b-rw, got %d %s", rec1.Code, rec1.Body.String())
	}

	// 2. When ALL nodes are ReadOnly, unscoped write still returns 403 Forbidden.
	h2, err := NewHub(Options{
		HubName:          "AllROHub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-ro",
		StaticNodes:      []string{"ro-1=" + roSrv.URL, "ro-2=" + rwSrv.URL},
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub h2: %v", err)
	}
	defer h2.Stop()
	for _, id := range []string{"ro-1", "ro-2"} {
		c, _ := h2.store.GetNode(id)
		c.ReadOnly = true
		_, _ = h2.store.UpsertNode(c)
	}
	h2.ProbeAllNodes(context.Background())

	w2 := h2.WrapHandler(http.NotFoundHandler())
	rec2 := httptest.NewRecorder()
	w2.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/gateway/terminal/create", strings.NewReader(`{}`)))
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when all nodes are ReadOnly, got %d %s", rec2.Code, rec2.Body.String())
	}
}

func TestWorktreePRTopLevelWorkspaceUrisDenyPaths(t *testing.T) {
	var prHits atomic.Int32
	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSON(w, http.StatusOK, map[string]any{"status": "connected", "antigravity": map[string]any{"connected": true}})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSON(w, http.StatusOK, map[string]any{"trajectorySummaries": map[string]any{}})
		case "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory":
			var req struct {
				CascadeID string `json:"cascadeId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.CascadeID != "cid-top-secret" {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"trajectory": map[string]any{
					"cascadeId":     "cid-top-secret",
					"workspaceUris": []string{"file:///secret/repo"},
				},
			})
		case "/gateway/worktree/pr":
			prHits.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer nodeSrv.Close()

	h, err := NewHub(Options{
		HubName:          "TopLevelUrisHub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-top-uris",
		StaticNodes:      []string{"rw-node=" + nodeSrv.URL},
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	cfg, _ := h.store.GetNode("rw-node")
	cfg.DenyPaths = []string{"/secret/repo"}
	_, _ = h.store.UpsertNode(cfg)
	h.indexCascade("cid-top-secret", "rw-node")

	wrapped := h.WrapHandler(http.NotFoundHandler())
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/gateway/worktree/pr",
		strings.NewReader(`{"cascadeId":"cid-top-secret","workspaceUri":"file:///ok/repo"}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for top-level trajectory.workspaceUris DenyPaths match, got %d (%s)", rec.Code, rec.Body.String())
	}
	if prHits.Load() != 0 {
		t.Fatalf("expected 0 /gateway/worktree/pr hits on node when denied, got %d", prHits.Load())
	}

	// Missing cascadeId on /gateway/worktree/pr must fail closed with 404 (not fall back to local/default).
	var localPRHits atomic.Int32
	localHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gateway/worktree/pr" {
			localPRHits.Add(1)
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "no workspace"})
			return
		}
		http.NotFound(w, r)
	})
	hLocal, err := NewHub(Options{
		HubName:          "WorktreePRFailClosedHub",
		Headless:         false,
		DataDir:          t.TempDir(),
		Secret:           "sec-wpfc",
		StaticNodes:      []string{"rw-node=" + nodeSrv.URL},
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub local: %v", err)
	}
	defer hLocal.Stop()
	recMissing := httptest.NewRecorder()
	hLocal.WrapHandler(localHandler).ServeHTTP(recMissing, httptest.NewRequest(http.MethodPost, "/gateway/worktree/pr", strings.NewReader(`{"cascadeId":"cid-missing","title":"x"}`)))
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("expected 404 fail-closed for missing cascadeId on /gateway/worktree/pr, got %d (%s)", recMissing.Code, recMissing.Body.String())
	}
	if localPRHits.Load() != 0 {
		t.Fatalf("expected 0 local /gateway/worktree/pr hits for missing cascadeId, got %d", localPRHits.Load())
	}
}

func TestVerifyAndMigrateNodeIP_TunnelGuardAndDiscovery(t *testing.T) {
	var verifyHits atomic.Int32
	lanProbeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/hub/verify" {
			verifyHits.Add(1)
			var req HubVerifyRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, HubVerifyResponse{
				NodeID: "tun-node-1",
				Proof:  ComputeVerifyProof("mgy_node_secret_tok", req.HubID, "tun-node-1", req.Nonce),
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer lanProbeSrv.Close()

	h, err := NewHub(Options{
		HubName:          "TunGuardHub",
		HubID:            "hub-tun-guard",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "tun-guard-sec",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	wantBase := TunnelBaseURL("tun-node-1")
	existing, err := h.store.UpsertNode(NodeConfig{
		ID:        "tun-node-1",
		Name:      "TunNode",
		BaseURL:   wantBase,
		Token:     "mgy_node_secret_tok",
		Transport: TransportTunnel,
		Enabled:   true,
	})
	if err != nil {
		t.Fatalf("UpsertNode: %v", err)
	}

	if ok := h.verifyAndMigrateNodeIP(existing, lanProbeSrv.URL, "TunNode"); ok {
		t.Fatal("expected verifyAndMigrateNodeIP to reject TransportTunnel node")
	}
	if verifyHits.Load() != 0 {
		t.Fatalf("expected 0 /api/v1/hub/verify calls for tunnel node, got %d", verifyHits.Load())
	}

	// Verify handleDiscoveryPacket (both shared-secret and standalone) never overwrites tunnel node.
	probeURL, _ := url.Parse(lanProbeSrv.URL)
	_, portStr, _ := net.SplitHostPort(probeURL.Host)
	var probePort int
	_, _ = fmt.Sscanf(portStr, "%d", &probePort)
	remote := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 49999}

	h.handleDiscoveryPacket(DiscoveryPacket{
		Type:        pktTypeNodeAnnounce,
		NodeID:      "tun-node-1",
		Name:        "TunNode",
		Mode:        "node",
		Port:        probePort,
		ClusterHash: ClusterFingerprint("tun-guard-sec"),
	}, remote)
	h.handleDiscoveryPacket(DiscoveryPacket{
		Type:   pktTypeNodeAnnounce,
		NodeID: "tun-node-1",
		Name:   "TunNode",
		Mode:   "standalone",
		Port:   probePort,
	}, remote)

	after, ok := h.store.GetNode("tun-node-1")
	if !ok || after.Transport != TransportTunnel || after.BaseURL != wantBase {
		t.Fatalf("expected tunnel node preserved, got ok=%v node=%+v", ok, after)
	}
}

func TestCrossNodeDecoyWorkspaceURICascadePrecedence(t *testing.T) {
	var hitsA struct {
		pr, git, diff, wtCreate atomic.Int32
	}
	var hitsB struct {
		pr, git, diff atomic.Int32
	}

	nodeASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSON(w, http.StatusOK, map[string]any{"status": "connected", "antigravity": map[string]any{"connected": true}})
		case "/api/exa.language_server_pb.LanguageServerService/ReadProjects":
			writeJSON(w, http.StatusOK, map[string]any{
				"projects": []map[string]any{
					{"projectId": "proj-a", "name": "ok-repo", "workspaceUris": []string{"file:///ok/repo"}},
				},
			})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSON(w, http.StatusOK, map[string]any{"trajectorySummaries": map[string]any{}})
		case "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory":
			http.NotFound(w, r)
		case "/gateway/worktree/pr":
			hitsA.pr.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": "A"})
		case "/gateway/git/status":
			hitsA.git.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": "A"})
		case "/gateway/worktree/diff":
			hitsA.diff.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": "A"})
		case "/gateway/worktree/create":
			hitsA.wtCreate.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": "A"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer nodeASrv.Close()

	nodeBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSON(w, http.StatusOK, map[string]any{"status": "connected", "antigravity": map[string]any{"connected": true}})
		case "/api/exa.language_server_pb.LanguageServerService/ReadProjects":
			writeJSON(w, http.StatusOK, map[string]any{"projects": []map[string]any{}})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSON(w, http.StatusOK, map[string]any{"trajectorySummaries": map[string]any{}})
		case "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory":
			var req struct {
				CascadeID string `json:"cascadeId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.CascadeID {
			case "cid-secret-b":
				writeJSON(w, http.StatusOK, map[string]any{
					"trajectory": map[string]any{
						"cascadeId":     "cid-secret-b",
						"workspaceUris": []string{"file:///secret/repo"},
					},
				})
			case "cid-allow-b":
				writeJSON(w, http.StatusOK, map[string]any{
					"trajectory": map[string]any{
						"cascadeId":     "cid-allow-b",
						"workspaceUris": []string{"file:///ok/b-repo"},
					},
				})
			default:
				http.NotFound(w, r)
			}
		case "/gateway/worktree/pr":
			hitsB.pr.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": "B"})
		case "/gateway/git/status":
			hitsB.git.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": "B"})
		case "/gateway/worktree/diff":
			hitsB.diff.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "node": "B"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer nodeBSrv.Close()

	h, err := NewHub(Options{
		HubName:          "DecoyPrecedenceHub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-decoy-prec",
		StaticNodes:      []string{"nodeA=" + nodeASrv.URL, "nodeB=" + nodeBSrv.URL},
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	cfgB, _ := h.store.GetNode("nodeB")
	cfgB.DenyPaths = []string{"/secret/repo"}
	_, _ = h.store.UpsertNode(cfgB)

	wrapped := h.WrapHandler(http.NotFoundHandler())

	// Warm workspaceIndex via ReadProjects so NodeA uniquely owns file:///ok/repo,
	// while keeping cascadeIndex cold for cid-secret-b and cid-allow-b.
	recReadProj := httptest.NewRecorder()
	wrapped.ServeHTTP(recReadProj, httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/ReadProjects", strings.NewReader(`{}`)))
	if recReadProj.Code != http.StatusOK {
		t.Fatalf("ReadProjects failed: %d (%s)", recReadProj.Code, recReadProj.Body.String())
	}

	// 1. Cold cascadeIndex: cid-secret-b + decoy workspaceUri on /gateway/worktree/pr -> 403 (0 hits on NodeA & NodeB).
	rec1 := httptest.NewRecorder()
	wrapped.ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/gateway/worktree/pr",
		strings.NewReader(`{"cascadeId":"cid-secret-b","workspaceUri":"file:///ok/repo"}`)))
	if rec1.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on cold cid-secret-b + decoy workspaceUri, got %d (%s)", rec1.Code, rec1.Body.String())
	}
	if hitsA.pr.Load() != 0 || hitsB.pr.Load() != 0 {
		t.Fatalf("expected 0 /gateway/worktree/pr hits on nodeA and nodeB, got A=%d B=%d", hitsA.pr.Load(), hitsB.pr.Load())
	}

	// 2. Warm cascadeIndex: repeat cid-secret-b + decoy workspaceUri on /gateway/worktree/pr -> still 403 (0 hits on NodeA & NodeB).
	rec1Warm := httptest.NewRecorder()
	wrapped.ServeHTTP(rec1Warm, httptest.NewRequest(http.MethodPost, "/gateway/worktree/pr",
		strings.NewReader(`{"cascadeId":"cid-secret-b","workspaceUri":"file:///ok/repo"}`)))
	if rec1Warm.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on warm cid-secret-b + decoy workspaceUri, got %d (%s)", rec1Warm.Code, rec1Warm.Body.String())
	}
	if hitsA.pr.Load() != 0 || hitsB.pr.Load() != 0 {
		t.Fatalf("expected 0 /gateway/worktree/pr hits on warm retry, got A=%d B=%d", hitsA.pr.Load(), hitsB.pr.Load())
	}

	// 3. Missing cascadeId + decoy workspaceUri on /gateway/worktree/pr -> 404 fail-closed (0 hits on NodeA & NodeB).
	rec2 := httptest.NewRecorder()
	wrapped.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/gateway/worktree/pr",
		strings.NewReader(`{"cascadeId":"cid-nonexistent-999","workspaceUri":"file:///ok/repo"}`)))
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on missing cascadeId + decoy workspaceUri, got %d (%s)", rec2.Code, rec2.Body.String())
	}
	if hitsA.pr.Load() != 0 || hitsB.pr.Load() != 0 {
		t.Fatalf("expected 0 /gateway/worktree/pr hits for missing cid, got A=%d B=%d", hitsA.pr.Load(), hitsB.pr.Load())
	}

	// 4. /gateway/git/status cross-node decoy tests (403 denied, 404 missing, 200 positive cross-node cascade precedence).
	recGitDeny := httptest.NewRecorder()
	wrapped.ServeHTTP(recGitDeny, httptest.NewRequest(http.MethodPost, "/gateway/git/status",
		strings.NewReader(`{"cascadeId":"cid-secret-b","workspaceUri":"file:///ok/repo"}`)))
	if recGitDeny.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on /gateway/git/status cid-secret-b + decoy workspaceUri, got %d (%s)", recGitDeny.Code, recGitDeny.Body.String())
	}
	if hitsA.git.Load() != 0 || hitsB.git.Load() != 0 {
		t.Fatalf("expected 0 /gateway/git/status hits on denied cid, got A=%d B=%d", hitsA.git.Load(), hitsB.git.Load())
	}

	recGitMissing := httptest.NewRecorder()
	wrapped.ServeHTTP(recGitMissing, httptest.NewRequest(http.MethodPost, "/gateway/git/status",
		strings.NewReader(`{"cascadeId":"cid-nonexistent-999","workspaceUri":"file:///ok/repo"}`)))
	if recGitMissing.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on /gateway/git/status missing cid + decoy workspaceUri, got %d (%s)", recGitMissing.Code, recGitMissing.Body.String())
	}
	if hitsA.git.Load() != 0 {
		t.Fatalf("expected 0 /gateway/git/status hits on nodeA for missing cid, got %d", hitsA.git.Load())
	}

	recGitAllow := httptest.NewRecorder()
	wrapped.ServeHTTP(recGitAllow, httptest.NewRequest(http.MethodPost, "/gateway/git/status",
		strings.NewReader(`{"cascadeId":"cid-allow-b","workspaceUri":"file:///ok/repo"}`)))
	if recGitAllow.Code != http.StatusOK || !strings.Contains(recGitAllow.Body.String(), `"node":"B"`) {
		t.Fatalf("expected 200 routed to nodeB for cid-allow-b + decoy workspaceUri, got %d (%s)", recGitAllow.Code, recGitAllow.Body.String())
	}
	if hitsA.git.Load() != 0 || hitsB.git.Load() != 1 {
		t.Fatalf("expected A=0 B=1 /gateway/git/status hits, got A=%d B=%d", hitsA.git.Load(), hitsB.git.Load())
	}

	// 5. /gateway/worktree/diff cross-node decoy tests (403 denied, 404 missing).
	recDiffDeny := httptest.NewRecorder()
	wrapped.ServeHTTP(recDiffDeny, httptest.NewRequest(http.MethodPost, "/gateway/worktree/diff",
		strings.NewReader(`{"cascadeId":"cid-secret-b","worktreeDirUri":"file:///ok/repo"}`)))
	if recDiffDeny.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on /gateway/worktree/diff cid-secret-b + decoy worktreeDirUri, got %d (%s)", recDiffDeny.Code, recDiffDeny.Body.String())
	}
	if hitsA.diff.Load() != 0 || hitsB.diff.Load() != 0 {
		t.Fatalf("expected 0 /gateway/worktree/diff hits on denied cid, got A=%d B=%d", hitsA.diff.Load(), hitsB.diff.Load())
	}

	recDiffMissing := httptest.NewRecorder()
	wrapped.ServeHTTP(recDiffMissing, httptest.NewRequest(http.MethodPost, "/gateway/worktree/diff",
		strings.NewReader(`{"cascadeId":"cid-nonexistent-999","worktreeDirUri":"file:///ok/repo"}`)))
	if recDiffMissing.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on /gateway/worktree/diff missing cid + decoy worktreeDirUri, got %d (%s)", recDiffMissing.Code, recDiffMissing.Body.String())
	}
	if hitsA.diff.Load() != 0 {
		t.Fatalf("expected 0 /gateway/worktree/diff hits on nodeA for missing cid, got %d", hitsA.diff.Load())
	}

	// 6. Creation route (/gateway/worktree/create) without cascadeId still resolves via workspaceIndex to nodeA.
	recCreate := httptest.NewRecorder()
	wrapped.ServeHTTP(recCreate, httptest.NewRequest(http.MethodPost, "/gateway/worktree/create",
		strings.NewReader(`{"repoUri":"file:///ok/repo"}`)))
	if recCreate.Code != http.StatusOK || !strings.Contains(recCreate.Body.String(), `"node":"A"`) {
		t.Fatalf("expected /gateway/worktree/create to route via workspaceIndex to nodeA, got %d (%s)", recCreate.Code, recCreate.Body.String())
	}
	if hitsA.wtCreate.Load() != 1 {
		t.Fatalf("expected 1 /gateway/worktree/create hit on nodeA, got %d", hitsA.wtCreate.Load())
	}
}

func TestProxyTunnelStreamHalfCloseImmediateEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Local HTTP/1.0 close-delimited server (writes 967 bytes and closes TCP).
	body967 := strings.Repeat("A", 920)
	rawPayload := "HTTP/1.0 200 OK\r\nContent-Type: text/plain\r\n\r\n" + body967
	if len(rawPayload) < 960 {
		t.Fatalf("unexpected payload len %d", len(rawPayload))
	}
	localLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen local: %v", err)
	}
	defer localLn.Close()
	go func() {
		for {
			c, err := localLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				buf := make([]byte, 512)
				_, _ = conn.Read(buf)
				_, _ = conn.Write([]byte(rawPayload))
			}(c)
		}
	}()

	// 2. Real TCP-backed yamux Client/Server pair.
	muxLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mux: %v", err)
	}
	defer muxLn.Close()

	srvConnCh := make(chan net.Conn, 1)
	go func() {
		c, _ := muxLn.Accept()
		srvConnCh <- c
	}()
	cliConn, err := net.Dial("tcp", muxLn.Addr().String())
	if err != nil {
		t.Fatalf("dial mux: %v", err)
	}
	defer cliConn.Close()
	srvConn := <-srvConnCh
	defer srvConn.Close()

	hubSess, err := yamux.Client(cliConn, tunnelYamuxConfig())
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	defer hubSess.Close()
	nodeSess, err := yamux.Server(srvConn, tunnelYamuxConfig())
	if err != nil {
		t.Fatalf("yamux.Server: %v", err)
	}
	defer nodeSess.Close()

	doneAccept := make(chan struct{})
	go func() {
		defer close(doneAccept)
		for {
			st, aErr := nodeSess.Accept()
			if aErr != nil {
				return
			}
			go proxyTunnelStream(ctx, st, localLn.Addr().String())
		}
	}()

	stream, err := hubSess.Open()
	if err != nil {
		t.Fatalf("hubSess.Open: %v", err)
	}
	defer stream.Close()

	if _, err := stream.Write([]byte("GET /healthz HTTP/1.0\r\nHost: 127.0.0.1\r\n\r\n")); err != nil {
		t.Fatalf("stream.Write: %v", err)
	}
	// Do NOT close stream before ReadAll: proxyTunnelStream must send yamux FIN on localConn EOF!
	_ = stream.SetReadDeadline(time.Now().Add(2 * time.Second))
	start := time.Now()
	got, err := io.ReadAll(stream)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("io.ReadAll(stream) failed (elapsed=%v): %v", elapsed, err)
	}
	if string(got) != rawPayload {
		t.Fatalf("payload mismatch: len=%d want=%d", len(got), len(rawPayload))
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("expected immediate EOF on localConn close, stalled for %v", elapsed)
	}
	_ = nodeSess.Close()
	<-doneAccept
}

func TestDeviceFocusLRUEvictionAndTTLExpiry(t *testing.T) {
	h, err := NewHub(Options{
		HubName:          "FocusLRU-Hub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "focus-lru-sec",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	_, _ = h.store.UpsertNode(NodeConfig{
		ID: "node-focus-a", Name: "NodeA", BaseURL: "http://127.0.0.1:19001", Enabled: true,
	})

	// 1. Insert maxTrackedDeviceFocus + 20 distinct devices; LRU entries should evict cleanly keeping cap == 1024.
	var firstKey string
	for i := 0; i < maxTrackedDeviceFocus+20; i++ {
		req := httptest.NewRequest(http.MethodPost, "/gateway/slash-commands", nil)
		req.Header.Set("Authorization", fmt.Sprintf("Bearer t5-lru-tok-%d", i))
		if i == 0 {
			firstKey = h.ext.deviceFocusKey(req)
		}
		h.ext.recordDeviceFocus(req, "node-focus-a", fmt.Sprintf("cid-%d", i))
	}
	h.ext.focusMu.RLock()
	total := len(h.ext.deviceFocus)
	_, hasFirst := h.ext.deviceFocus[firstKey]
	h.ext.focusMu.RUnlock()
	if total != maxTrackedDeviceFocus {
		t.Fatalf("expected deviceFocus len == %d, got %d", maxTrackedDeviceFocus, total)
	}
	if hasFirst {
		t.Fatalf("expected oldest entry %q evicted under LRU cap", firstKey)
	}

	// 2. Expired TTL entry (>2h) is ignored by lookupDeviceFocus and pruned on next recordDeviceFocus.
	expiredReq := httptest.NewRequest(http.MethodGet, "/gateway/slash-commands", nil)
	expiredReq.RemoteAddr = "203.0.113.10:5555"
	expiredKey := h.ext.deviceFocusKey(expiredReq)
	h.ext.focusMu.Lock()
	h.ext.deviceFocus[expiredKey] = deviceFocusEntry{
		nodeID:    "node-focus-a",
		cascadeID: "cid-expired",
		updatedAt: time.Now().Add(-(deviceFocusTTL + time.Minute)),
	}
	h.ext.focusMu.Unlock()

	if nid, ok := h.ext.lookupDeviceFocus(expiredReq); ok || nid != "" {
		t.Fatalf("expected expired deviceFocus entry to miss, got (%q, %v)", nid, ok)
	}
	freshReq := httptest.NewRequest(http.MethodGet, "/gateway/slash-commands", nil)
	freshReq.RemoteAddr = "203.0.113.11:5556"
	h.ext.recordDeviceFocus(freshReq, "node-focus-a", "cid-fresh")
	h.ext.focusMu.RLock()
	_, stillHasExpired := h.ext.deviceFocus[expiredKey]
	h.ext.focusMu.RUnlock()
	if stillHasExpired {
		t.Fatalf("expected expired deviceFocus entry pruned on recordDeviceFocus")
	}
}

func TestFlushRoutesConcurrentNoTmpLeftover(t *testing.T) {
	dataDir := t.TempDir()
	h, err := NewHub(Options{
		HubName:          "FlushConc-Hub",
		Headless:         true,
		DataDir:          dataDir,
		Secret:           "flush-conc-sec",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				h.indexCascade(fmt.Sprintf("cid-%d-%d", id, j), "node-1")
				h.ext.indexTerminal(fmt.Sprintf("term-%d-%d", id, j), "node-1")
				h.ext.flushRoutes()
			}
		}(g)
	}
	wg.Wait()
	h.ext.flushRoutes()

	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, ent := range entries {
		if strings.Contains(ent.Name(), ".tmp") {
			t.Fatalf("unexpected temp file leftover: %s", ent.Name())
		}
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, hubRoutesFilename))
	if err != nil {
		t.Fatalf("ReadFile hub_routes.json: %v", err)
	}
	var pr persistedRoutes
	if err := json.Unmarshal(raw, &pr); err != nil {
		t.Fatalf("invalid JSON in hub_routes.json: %v (%s)", err, string(raw))
	}
	if len(pr.Cascades) != 320 || len(pr.Terminals) != 320 {
		t.Fatalf("expected 320 cascades & 320 terminals persisted, got %d & %d", len(pr.Cascades), len(pr.Terminals))
	}
}

func TestHubPermissionsBugAFix(t *testing.T) {
	var roGet, roPost, rwGet, rwPost atomic.Int32
	roSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			roGet.Add(1)
		} else {
			roPost.Add(1)
		}
		writeJSON(w, http.StatusOK, map[string]any{"source": "ro", "mode": "auto"})
	}))
	defer roSrv.Close()
	rwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			rwGet.Add(1)
		} else {
			rwPost.Add(1)
		}
		writeJSON(w, http.StatusOK, map[string]any{"source": "rw", "mode": "review"})
	}))
	defer rwSrv.Close()

	h, err := NewHub(Options{
		HubName:          "PermBugA-Hub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "perm-a-sec",
		ReadOnlyDefault:  "ro-id",
		WriteDefault:     "rw-id",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	_, _ = h.store.UpsertNode(NodeConfig{ID: "ro-id", Name: "RO", BaseURL: roSrv.URL, Enabled: true, ReadOnly: true})
	_, _ = h.store.UpsertNode(NodeConfig{ID: "rw-id", Name: "RW", BaseURL: rwSrv.URL, Enabled: true, ReadOnly: false})
	wrapped := h.WrapHandler(http.NotFoundHandler())

	// GET unscoped -> ro-id (-readonly-default); GET ?node=rw-id -> rw-id
	recGetRO := httptest.NewRecorder()
	wrapped.ServeHTTP(recGetRO, httptest.NewRequest(http.MethodGet, "/gateway/permissions", nil))
	if recGetRO.Code != http.StatusOK || !strings.Contains(recGetRO.Body.String(), `"ro"`) {
		t.Fatalf("unscoped GET expected ro-id, got %d %s", recGetRO.Code, recGetRO.Body.String())
	}
	recGetRW := httptest.NewRecorder()
	wrapped.ServeHTTP(recGetRW, httptest.NewRequest(http.MethodGet, "/gateway/permissions?node=rw-id", nil))
	if recGetRW.Code != http.StatusOK || !strings.Contains(recGetRW.Body.String(), `"rw"`) {
		t.Fatalf("explicit GET ?node=rw-id expected rw-id, got %d %s", recGetRW.Code, recGetRW.Body.String())
	}

	// POST explicit ReadOnly (?node=, ?mgy_node=, body nodeId) -> 403
	for _, tc := range []struct {
		target string
		body   string
	}{
		{"/gateway/permissions?node=ro-id", `{"mode":"auto"}`},
		{"/gateway/permissions?mgy_node=ro-id", `{"mode":"auto"}`},
		{"/gateway/permissions", `{"nodeId":"ro-id","mode":"auto"}`},
	} {
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.body)))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST %s expected 403, got %d %s", tc.target, rec.Code, rec.Body.String())
		}
	}
	if roPost.Load() != 0 {
		t.Fatalf("expected 0 POST hits on ro-id, got %d", roPost.Load())
	}

	// Unscoped POST broadcast -> skips ro-id, hits rw-id
	recBcast := httptest.NewRecorder()
	wrapped.ServeHTTP(recBcast, httptest.NewRequest(http.MethodPost, "/gateway/permissions", strings.NewReader(`{"mode":"review"}`)))
	if recBcast.Code != http.StatusOK || roPost.Load() != 0 || rwPost.Load() != 1 {
		t.Fatalf("unscoped POST broadcast mismatch: code=%d ro=%d rw=%d", recBcast.Code, roPost.Load(), rwPost.Load())
	}

	// ActiveFilter=ro-id -> unscoped POST returns 403 without hitting rw-id
	h.store.SetActiveFilter("ro-id")
	recFilt := httptest.NewRecorder()
	wrapped.ServeHTTP(recFilt, httptest.NewRequest(http.MethodPost, "/gateway/permissions", strings.NewReader(`{"mode":"auto"}`)))
	if recFilt.Code != http.StatusForbidden || rwPost.Load() != 1 {
		t.Fatalf("ActiveFilter ro-id POST expected 403 without rw hit, got code=%d rw=%d", recFilt.Code, rwPost.Load())
	}
}

func TestDecodeNodePathForRequestLiteralTag(t *testing.T) {
	// 1. Local single-node Hub (non-headless, 0 remote nodes): preserves literal /tmp/proj [v2].
	localHub, err := NewHub(Options{
		HubName:          "LocalLit-Hub",
		Headless:         false,
		DataDir:          t.TempDir(),
		Secret:           "loc-lit",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub localHub: %v", err)
	}
	defer localHub.Stop()

	if nid, clean, ok := localHub.decodeNodePathForRequest("/tmp/proj [v2]", false); ok || clean != "/tmp/proj [v2]" || nid != "" {
		t.Fatalf("expected literal /tmp/proj [v2] preserved on local single-node Hub, got (%q, %q, %v)", nid, clean, ok)
	}

	// 2. Multi-node/Headless Hub:
	// - Without explicit node: unknown tag still decodes so fail-closed 404 triggers.
	// - With explicit node already set: unknown tag [v2] is preserved verbatim!
	// - Known node tag: decodes regardless of explicitNodeSet.
	multiHub, err := NewHub(Options{
		HubName:          "MultiLit-Hub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "mul-lit",
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub multiHub: %v", err)
	}
	defer multiHub.Stop()
	_, _ = multiHub.store.UpsertNode(NodeConfig{ID: "node-1", Name: "Node1", BaseURL: "http://127.0.0.1:19002", Enabled: true})

	if nid, _, ok := multiHub.decodeNodePathForRequest("/tmp/x [ghost-node]", false); !ok || nid != "ghost-node" {
		t.Fatalf("expected unscoped ghost-node decoded on multi-node Hub for fail-closed 404, got (%q, %v)", nid, ok)
	}
	if nid, clean, ok := multiHub.decodeNodePathForRequest("/tmp/proj [v2]", true); ok || clean != "/tmp/proj [v2]" || nid != "" {
		t.Fatalf("expected literal /tmp/proj [v2] preserved when explicit node already set, got (%q, %q, %v)", nid, clean, ok)
	}
	if nid, clean, ok := multiHub.decodeNodePathForRequest("/tmp/proj [node-1]", true); !ok || nid != "node-1" || clean != "/tmp/proj" {
		t.Fatalf("expected known node-1 decoded even when explicit node set, got (%q, %q, %v)", nid, clean, ok)
	}
}

func TestIteration2Remediations_FilesSubagentTaskLogPermissionsAndFailClosedPolicy(t *testing.T) {
	var mode atomic.Int32 // 0 = normal, 1 = delay 1.8s, 2 = error 500
	var subagentStopHits atomic.Int32
	var fileHits atomic.Int32
	var taskLogHits atomic.Int32
	var permGetHits atomic.Int32

	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSON(w, http.StatusOK, map[string]any{"status": "connected", "antigravity": map[string]any{"connected": true}})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			switch mode.Load() {
			case 1:
				time.Sleep(1800 * time.Millisecond)
			case 2:
				writeJSONError(w, http.StatusInternalServerError, "traj list error")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"trajectorySummaries": map[string]any{
					"cid-secret": map[string]any{
						"trajectoryMetadata": map[string]any{"workspaceUris": []string{"file:///secret/repo"}},
					},
					"cid-open": map[string]any{
						"trajectoryMetadata": map[string]any{"workspaceUris": []string{"file:///open/repo"}},
					},
					"cid-chat-only": map[string]any{
						"summary": "Standalone chat",
					},
				},
			})
		case "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory":
			switch mode.Load() {
			case 1:
				time.Sleep(1800 * time.Millisecond)
			case 2:
				writeJSONError(w, http.StatusInternalServerError, "traj get error")
				return
			}
			var req struct {
				CascadeID string `json:"cascadeId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.CascadeID {
			case "cid-secret", "sub-secret":
				writeJSON(w, http.StatusOK, map[string]any{
					"trajectory": map[string]any{
						"cascadeId":     req.CascadeID,
						"workspaceUris": []string{"file:///secret/repo"},
					},
				})
			case "cid-open", "sub-open":
				writeJSON(w, http.StatusOK, map[string]any{
					"trajectory": map[string]any{
						"cascadeId":     req.CascadeID,
						"workspaceUris": []string{"file:///open/repo"},
					},
				})
			case "cid-chat-only":
				writeJSON(w, http.StatusOK, map[string]any{
					"trajectory": map[string]any{"cascadeId": "cid-chat-only", "summary": "Chat"},
				})
			default:
				http.NotFound(w, r)
			}
		case "/api/v1/files/content", "/api/v1/files/raw":
			fileHits.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"uri": r.URL.Query().Get("uri"), "content": "ok"})
		case "/gateway/subagent/stop":
			subagentStopHits.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"success": true})
		case "/gateway/tasks/background/log":
			taskLogHits.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"content": "log-ok"})
		case "/gateway/permissions":
			permGetHits.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"mode": "default"})
		case "/gateway/cascade/star":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer nodeSrv.Close()

	h, err := NewHub(Options{
		HubName:          "RemediationUnitHub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-rem-unit",
		StaticNodes:      []string{"n1=" + nodeSrv.URL},
		ListTimeout:      1000 * time.Millisecond,
		ProbeTimeout:     400 * time.Millisecond,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()

	cfg, _ := h.store.GetNode("n1")
	cfg.DenyPaths = []string{"/secret/repo"}
	_, _ = h.store.UpsertNode(cfg)
	h.indexCascade("cid-secret", "n1")
	h.indexCascade("cid-open", "n1")
	h.indexCascade("cid-chat-only", "n1")
	h.indexCascade("cid-err", "n1")
	wrapped := h.WrapHandler(http.NotFoundHandler())

	// 1. handleCrossNodeFile: DenyPaths + unknown ?node= fail closed + EncodeNodePath decode
	for _, target := range []string{
		"/api/v1/files/content?node=n1&uri=" + url.QueryEscape("file:///secret/repo/a.txt"),
		"/api/v1/files/raw?node=n1&uri=" + url.QueryEscape("file:///secret/repo/a.txt"),
		"/api/v1/files/content?uri=" + url.QueryEscape("file:///secret/repo/a.txt?mgy_node=n1"),
		"/api/v1/files/content?uri=" + url.QueryEscape(EncodeNodePath("n1", "/secret/repo/a.txt")),
		"/api/v1/files/content?uri=" + url.QueryEscape("file:///secret/repo/a.txt"),
		"/api/v1/files/content?node=n1&uri=" + url.QueryEscape("file:///open/repo/a.txt") + "&cascade_id=cid-secret",
	} {
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for %s, got %d (%s)", target, rec.Code, rec.Body.String())
		}
	}
	recGhost := httptest.NewRecorder()
	wrapped.ServeHTTP(recGhost, httptest.NewRequest(http.MethodGet, "/api/v1/files/content?node=ghost-node&uri="+url.QueryEscape("file:///open/repo/a.txt"), nil))
	if recGhost.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown ?node=ghost-node, got %d (%s)", recGhost.Code, recGhost.Body.String())
	}
	if fileHits.Load() != 0 {
		t.Fatalf("expected 0 fileHits on denied/unknown requests, got %d", fileHits.Load())
	}
	recOK := httptest.NewRecorder()
	wrapped.ServeHTTP(recOK, httptest.NewRequest(http.MethodGet, "/api/v1/files/content?uri="+url.QueryEscape(EncodeNodePath("n1", "/open/repo/a.txt")), nil))
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 on allowed EncodeNodePath file, got %d (%s)", recOK.Code, recOK.Body.String())
	}

	// 2. handleSubagentStopRoute DenyPaths (cold & warm)
	recStopDeny := httptest.NewRecorder()
	wrapped.ServeHTTP(recStopDeny, httptest.NewRequest(http.MethodPost, "/gateway/subagent/stop", strings.NewReader(`{"conversationId":"sub-secret"}`)))
	if recStopDeny.Code != http.StatusForbidden || subagentStopHits.Load() != 0 {
		t.Fatalf("expected 403 and 0 stop hits for sub-secret, got code=%d hits=%d body=%s", recStopDeny.Code, subagentStopHits.Load(), recStopDeny.Body.String())
	}
	recStopOK := httptest.NewRecorder()
	wrapped.ServeHTTP(recStopOK, httptest.NewRequest(http.MethodPost, "/gateway/subagent/stop", strings.NewReader(`{"conversationId":"sub-open"}`)))
	if recStopOK.Code != http.StatusOK || subagentStopHits.Load() != 1 {
		t.Fatalf("expected 200 and 1 stop hit for sub-open, got code=%d hits=%d body=%s", recStopOK.Code, subagentStopHits.Load(), recStopOK.Body.String())
	}

	// 3. handleBackgroundTaskLogRoute & handleHubPermissions?cascadeId= DenyPaths
	recLogDeny := httptest.NewRecorder()
	wrapped.ServeHTTP(recLogDeny, httptest.NewRequest(http.MethodPost, "/gateway/tasks/background/log", strings.NewReader(`{"conversationId":"cid-secret","logUri":"file:///open/repo/t.log"}`)))
	if recLogDeny.Code != http.StatusForbidden || taskLogHits.Load() != 0 {
		t.Fatalf("expected 403 on task log cid-secret, got code=%d hits=%d body=%s", recLogDeny.Code, taskLogHits.Load(), recLogDeny.Body.String())
	}
	recLogURI := httptest.NewRecorder()
	wrapped.ServeHTTP(recLogURI, httptest.NewRequest(http.MethodPost, "/gateway/tasks/background/log", strings.NewReader(`{"logUri":"file:///secret/repo/.system_generated/tasks/t.log"}`)))
	if recLogURI.Code != http.StatusForbidden || taskLogHits.Load() != 0 {
		t.Fatalf("expected 403 on task log denied logUri, got code=%d hits=%d body=%s", recLogURI.Code, taskLogHits.Load(), recLogURI.Body.String())
	}
	recPermDeny := httptest.NewRecorder()
	wrapped.ServeHTTP(recPermDeny, httptest.NewRequest(http.MethodGet, "/gateway/permissions?cascadeId=cid-secret", nil))
	if recPermDeny.Code != http.StatusForbidden || permGetHits.Load() != 0 {
		t.Fatalf("expected 403 on GET /gateway/permissions?cascadeId=cid-secret, got code=%d hits=%d body=%s", recPermDeny.Code, permGetHits.Load(), recPermDeny.Body.String())
	}
	recPermOK := httptest.NewRecorder()
	wrapped.ServeHTTP(recPermOK, httptest.NewRequest(http.MethodGet, "/gateway/permissions?cascadeId=cid-open", nil))
	if recPermOK.Code != http.StatusOK || permGetHits.Load() != 1 {
		t.Fatalf("expected 200 on GET /gateway/permissions?cascadeId=cid-open, got code=%d hits=%d body=%s", recPermOK.Code, permGetHits.Load(), recPermOK.Body.String())
	}

	// 4. Legitimate chat-only cascade (empty workspace list on 200 summary/trajectory) allowed, while lookup failure fails closed!
	recChat := httptest.NewRecorder()
	wrapped.ServeHTTP(recChat, httptest.NewRequest(http.MethodPost, "/gateway/cascade/star", strings.NewReader(`{"cascadeId":"cid-chat-only","starred":true}`)))
	if recChat.Code != http.StatusOK {
		t.Fatalf("expected 200 for legitimate chat-only cascade, got %d (%s)", recChat.Code, recChat.Body.String())
	}
	mode.Store(2) // upstream lookup error 500
	recErr := httptest.NewRecorder()
	wrapped.ServeHTTP(recErr, httptest.NewRequest(http.MethodPost, "/gateway/cascade/star", strings.NewReader(`{"cascadeId":"cid-err","starred":true}`)))
	if recErr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 fail-closed when remote workspace lookup fails on DenyPaths node, got %d (%s)", recErr.Code, recErr.Body.String())
	}
}

func TestMultiNodeTaskSubagentAndRPCMuxPolicies(t *testing.T) {
	// 1. isReadOnlyRPCMuxMethod allowlist vs write methods
	for _, roPath := range []string{
		"/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory",
		"/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories",
		"/api/exa.language_server_pb.LanguageServerService/StreamAgentStateUpdates",
		"/api/exa.language_server_pb.LanguageServerService/JetboxSubscribeToSummaries",
		"/exa.language_server_pb.LanguageServerService/SubscribeToPlugins",
		"/api/exa.language_server_pb.LanguageServerService/WatchDirectory",
		"/api/exa.language_server_pb.LanguageServerService/ListTerminals",
		"/api/exa.language_server_pb.LanguageServerService/ReadProjects",
	} {
		if !isReadOnlyRPCMuxMethod(roPath) {
			t.Fatalf("expected isReadOnlyRPCMuxMethod(%q) == true", roPath)
		}
	}
	for _, rwPath := range []string{
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		"/api/exa.language_server_pb.LanguageServerService/StartCascade",
		"/api/exa.language_server_pb.LanguageServerService/DeleteCascadeTrajectory",
		"/api/exa.language_server_pb.LanguageServerService/UpdateConversationAnnotations",
		"/api/exa.language_server_pb.LanguageServerService/JetboxWriteState",
		"/api/exa.language_server_pb.LanguageServerService/CreateTerminal",
		"/api/exa.language_server_pb.LanguageServerService/WriteFile",
		"/api/exa.language_server_pb.LanguageServerService/StreamTerminalShellCommand",
	} {
		if isReadOnlyRPCMuxMethod(rwPath) {
			t.Fatalf("expected isReadOnlyRPCMuxMethod(%q) == false", rwPath)
		}
	}

	// 2. extractCascadeIDForRequest prioritizes recipient on /gateway/subagent/message
	if got := extractCascadeIDForRequest("/gateway/subagent/message", map[string]any{
		"cascadeId": "cid-open",
		"recipient": "sub-secret",
	}); got != "sub-secret" {
		t.Fatalf("expected recipient sub-secret, got %q", got)
	}
	if got := extractCascadeIDFromMap(map[string]any{"recipient": "sub-only"}); got != "sub-only" {
		t.Fatalf("expected extractCascadeIDFromMap recipient sub-only, got %q", got)
	}

	// 3. handleHubAttachmentUpload strips ?node= / ?mgy_node= and enforces ReadOnly / DenyPaths / unknown ?node=
	var lastUploadQuery string
	var uploadHits atomic.Int32
	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/attachments":
			uploadHits.Add(1)
			lastUploadQuery = r.URL.RawQuery
			writeJSON(w, http.StatusOK, proxy.Attachment{ID: "att-u1", Name: "ok.txt", Path: "/remote/ok.txt"})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			writeJSON(w, http.StatusOK, map[string]any{
				"trajectorySummaries": map[string]any{
					"cid-sec":  map[string]any{"workspaces": []map[string]any{{"workspaceFolderAbsoluteUri": "file:///secret/ws"}}},
					"cid-open": map[string]any{"workspaces": []map[string]any{{"workspaceFolderAbsoluteUri": "file:///open/ws"}}},
				},
			})
		case "/gateway/tasks/background":
			writeJSON(w, http.StatusOK, map[string]any{
				"tasks": []proxy.GlobalBackgroundTaskItem{
					{TaskID: "t-sec", ConversationID: "cid-sec", LogURI: "file:///secret/ws/t.log"},
					{TaskID: "t-open", ConversationID: "cid-open", LogURI: "file:///open/ws/t.log"},
				},
			})
		case "/gateway/tasks/background/log":
			writeJSON(w, http.StatusOK, map[string]any{"taskId": "t-open", "content": "OPEN_OK"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer nodeSrv.Close()

	h, err := NewHub(Options{
		HubName:          "PolicyUnitHub",
		Headless:         true,
		DataDir:          t.TempDir(),
		Secret:           "sec-policy-unit",
		StaticNodes:      []string{"n1=" + nodeSrv.URL},
		ListTimeout:      1000 * time.Millisecond,
		ProbeTimeout:     400 * time.Millisecond,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer h.Stop()
	n1, _ := h.store.GetNode("n1")
	n1.DenyPaths = []string{"/secret/ws"}
	_, _ = h.store.UpsertNode(n1)
	wrapped := h.WrapHandler(http.NotFoundHandler())

	// Allowed attachment upload with ?node=n1&cascadeId=cid-open strips ?node= before forwarding
	recOK := httptest.NewRecorder()
	wrapped.ServeHTTP(recOK, httptest.NewRequest(http.MethodPost, "/api/v1/attachments?node=n1&cascadeId=cid-open", strings.NewReader("hi")))
	if recOK.Code != http.StatusOK || uploadHits.Load() != 1 || lastUploadQuery != "cascadeId=cid-open" {
		t.Fatalf("expected 200 with stripped query cascadeId=cid-open, got code=%d hits=%d q=%q body=%s",
			recOK.Code, uploadHits.Load(), lastUploadQuery, recOK.Body.String())
	}

	// Denied cascadeId attachment upload blocked (403)
	recDeny := httptest.NewRecorder()
	wrapped.ServeHTTP(recDeny, httptest.NewRequest(http.MethodPost, "/api/v1/attachments?mgy_node=n1&cascadeId=cid-sec", strings.NewReader("hi")))
	if recDeny.Code != http.StatusForbidden || uploadHits.Load() != 1 {
		t.Fatalf("expected 403 for cid-sec upload, got code=%d hits=%d", recDeny.Code, uploadHits.Load())
	}

	// authorizeRPCMuxOpen unit check (Connect 5-byte envelope + plain JSON)
	makeOpenPayload := func(rpcPath string, body []byte) []byte {
		meta, _ := json.Marshal(map[string]any{"path": rpcPath})
		p := make([]byte, 4, 4+len(meta)+len(body))
		binary.BigEndian.PutUint32(p[:4], uint32(len(meta)))
		p = append(p, meta...)
		p = append(p, body...)
		return p
	}
	if msg := h.authorizeRPCMuxOpen(context.Background(), n1, makeOpenPayload("/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", []byte(`{"cascadeId":"cid-sec"}`))); msg == "" {
		t.Fatalf("expected authorizeRPCMuxOpen to block cid-sec")
	}
	if msg := h.authorizeRPCMuxOpen(context.Background(), n1, makeOpenPayload("/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", []byte(`{"cascadeId":"cid-open"}`))); msg != "" {
		t.Fatalf("expected authorizeRPCMuxOpen to allow cid-open, got %q", msg)
	}

	// Task log by taskId-only after /gateway/tasks/background
	recList := httptest.NewRecorder()
	wrapped.ServeHTTP(recList, httptest.NewRequest(http.MethodGet, "/gateway/tasks/background", nil))
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /gateway/tasks/background failed: %d", recList.Code)
	}
	recTaskDeny := httptest.NewRecorder()
	wrapped.ServeHTTP(recTaskDeny, httptest.NewRequest(http.MethodPost, "/gateway/tasks/background/log", strings.NewReader(`{"taskId":"t-sec"}`)))
	if recTaskDeny.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for taskId t-sec, got %d (%s)", recTaskDeny.Code, recTaskDeny.Body.String())
	}
	recTaskOK := httptest.NewRecorder()
	wrapped.ServeHTTP(recTaskOK, httptest.NewRequest(http.MethodPost, "/gateway/tasks/background/log", strings.NewReader(`{"taskId":"t-open"}`)))
	if recTaskOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for taskId t-open, got %d (%s)", recTaskOK.Code, recTaskOK.Body.String())
	}
}
