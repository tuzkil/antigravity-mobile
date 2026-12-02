package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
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

	"github.com/gorilla/websocket"

	"antigravity-mobile/internal/auth"
	"antigravity-mobile/internal/hub"
	"antigravity-mobile/internal/proxy"
)

func t5ValidPNGBase64() string {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 30), G: uint8(y * 30), B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func t5WarmCascadeIndex(t *testing.T, client *Client) {
	t.Helper()
	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories",
		map[string]any{},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("warm GetAllCascadeTrajectories failed: code=%d err=%v body=%s", code, err, string(body))
	}
}

func t5UploadAttachment(t *testing.T, client *Client, filename string, data []byte, contentType string) proxy.Attachment {
	t.Helper()
	if contentType == "" {
		contentType = "text/plain"
	}
	resp, body, err := client.Do(http.MethodPost, "/api/v1/attachments", data, map[string]string{
		"Content-Type": contentType,
		"X-File-Name":  url.PathEscape(filename),
	})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("upload attachment %q failed: resp=%v err=%v body=%s", filename, resp, err, string(body))
	}
	var att proxy.Attachment
	if err := json.Unmarshal(body, &att); err != nil || att.ID == "" {
		t.Fatalf("decode attachment response failed: err=%v body=%s", err, string(body))
	}
	return att
}

// =========================================================================
// Tier 5 Adversarial Coverage Hardening (8 Tests)
// =========================================================================

// 1. Yamux 32-stream concurrency + rapid session replacement + HTTP/1.0 close-delimited EOF (Bug B).
func TestTier5_YamuxHighConcurrencyAndRapidSessionReplacement(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-Yamux-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-yamux-secret",
		ProbeTimeout:  800 * time.Millisecond,
		ListTimeout:   3 * time.Second,
	})

	tunEnv := NewNodeEnv(t)
	tunLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "t5ymx"})
	tunLS.AddCascade("cid-t5-ymx", "Yamux Stress", tunEnv.WorkspaceRoot, nil)
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:   "T5-Yamux-Node",
		Env:    tunEnv,
		MockLS: tunLS,
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-Yamux-Phone", "ios", false)
	t5WarmCascadeIndex(t, client)

	// Part A: Raw HTTP/1.0 close-delimited response (no Content-Length) over real yamux tunnel must return EOF immediately (<1s, not 3s stall).
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen raw HTTP/1.0 server: %v", err)
	}
	defer rawLn.Close()
	go func() {
		for {
			conn, aErr := rawLn.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, lErr := r.ReadString('\n')
					if lErr != nil || line == "\r\n" || line == "\n" {
						break
					}
				}
				_, _ = c.Write([]byte("HTTP/1.0 200 OK\r\nContent-Type: application/json\r\n\r\n{\"gateway_name\":\"http10-eof\",\"lines\":[\"fast\"]}"))
			}(conn)
		}
	}()

	http10Dir := t.TempDir()
	http10ID := "t5-http10-node"
	if err := hub.SaveNodeCredentials(http10Dir, hub.NodeCredentials{NodeID: http10ID, NodeName: "T5-HTTP10"}); err != nil {
		t.Fatalf("SaveNodeCredentials: %v", err)
	}
	agCtx, agCancel := context.WithCancel(context.Background())
	t.Cleanup(agCancel)
	http10Agent, err := hub.NewNodeAgent(hub.NodeAgentOptions{
		DataDir:            http10Dir,
		NodeName:           "T5-HTTP10",
		DisableDiscovery:   true,
		HubURL:             hubStack.URL(),
		HubSecret:          "t5-yamux-secret",
		UseTunnel:          true,
		InsecureSkipVerify: true,
		LocalTarget:        rawLn.Addr().String(),
	})
	if err != nil {
		t.Fatalf("NewNodeAgent http10: %v", err)
	}
	http10Agent.Start(agCtx)
	WaitForNodeOnline(t, hubStack, http10ID, true, 5*time.Second)

	startEOF := time.Now()
	var diagOut map[string]any
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/diagnostics/logs?node="+url.QueryEscape(http10ID), nil, &diagOut)
	elapsed := time.Since(startEOF)
	if err != nil || code != http.StatusOK || diagOut["gateway_name"] != "http10-eof" {
		t.Fatalf("HTTP/1.0 close-delimited tunnel call failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("HTTP/1.0 close-delimited tunnel call stalled (%v >= 1.5s), expected immediate yamux FIN", elapsed)
	}
	agCancel()

	// Part B: 32 concurrent HTTP + streaming + WS calls over tunNode while rapidly replacing the tunnel session.
	var wg sync.WaitGroup
	var okHTTP atomic.Int32
	var okWS atomic.Int32
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sc, _, cErr := client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectorySteps", map[string]any{
				"cascadeId": "cid-t5-ymx",
			}, nil)
			if cErr == nil && sc == http.StatusOK {
				okHTTP.Add(1)
			}
		}(i)
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			wsConn, resp, dErr := client.DialWS("/connect-websocket?node="+url.QueryEscape(tunNode.NodeID), nil, nil)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if dErr != nil {
				return
			}
			defer wsConn.Close()
			_ = wsConn.SetReadDeadline(time.Now().Add(3 * time.Second))
			if err := wsConn.WriteMessage(websocket.BinaryMessage, []byte("ping")); err == nil {
				if _, _, rErr := wsConn.ReadMessage(); rErr == nil {
					okWS.Add(1)
				}
			}
		}(i)
	}
	wg.Wait()
	if okHTTP.Load() != 24 || okWS.Load() != 8 {
		t.Fatalf("expected all 24 HTTP + 8 WS concurrent yamux streams to succeed, got http=%d ws=%d", okHTTP.Load(), okWS.Load())
	}

	// Rapidly replace the tunnel session with matching node_token via NodeAgent restart.
	nodeDataDir := tunNode.Stack.DataDir
	tunNode.Stack.Stop()
	for round := 0; round < 3; round++ {
		replSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(fmt.Sprintf(`{"status":"connected","gatewayName":"T5-Yamux-Node","round":%d}`, round)))
		}))
		rCtx, rCancel := context.WithCancel(context.Background())
		ag, agErr := hub.NewNodeAgent(hub.NodeAgentOptions{
			DataDir:            nodeDataDir,
			NodeName:           "T5-Yamux-Node",
			DisableDiscovery:   true,
			HubURL:             hubStack.URL(),
			UseTunnel:          true,
			InsecureSkipVerify: true,
			LocalTarget:        strings.TrimPrefix(replSrv.URL, "http://"),
		})
		if agErr != nil {
			rCancel()
			replSrv.Close()
			t.Fatalf("replacement NewNodeAgent round %d: %v", round, agErr)
		}
		ag.Start(rCtx)
		WaitForNodeOnline(t, hubStack, tunNode.NodeID, true, 5*time.Second)
		sc, respBody, cErr := client.DoJSON(http.MethodGet, "/gateway/status?node="+url.QueryEscape(tunNode.NodeID), nil, nil)
		if cErr != nil || sc != http.StatusOK {
			rCancel()
			replSrv.Close()
			t.Fatalf("post-replacement GET /gateway/status round %d failed: code=%d err=%v body=%s", round, sc, cErr, string(respBody))
		}
		rCancel()
		replSrv.Close()
	}
}

// 2. /gateway/permissions ReadOnly, explicit ?node=/nodeId, ActiveFilter, and -readonly-default (Bug A).
func TestTier5_PermissionsReadOnlyExplicitNodeAndReadOnlyDefault(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	roLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "t5ro"})
	rwLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "t5rw"})

	roNodeID := "t5-perm-ro"
	rwNodeID := "t5-perm-rw"
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:             hubEnv,
		Name:            "T5-Perm-Hub",
		Headless:        true,
		HubSecret:       "t5-perm-sec",
		ReadOnlyDefault: roNodeID,
		WriteDefault:    rwNodeID,
		ProbeInterval:   100 * time.Millisecond,
	})

	roDir := NewNodeEnv(t)
	roStack := StartNodeStack(t, GatewayStackOptions{Env: roDir, Name: "Perm-RO", ListenLoopback: true, MockLS: roLS})
	rwDir := NewNodeEnv(t)
	rwStack := StartNodeStack(t, GatewayStackOptions{Env: rwDir, Name: "Perm-RW", ListenLoopback: true, MockLS: rwLS})

	if _, err := hubStack.Hub.Store().UpsertNode(hub.NodeConfig{
		ID: roNodeID, Name: "Perm-RO", BaseURL: roStack.URL(), Token: "tok-ro-1",
		Transport: hub.TransportLAN, Enabled: true, ReadOnly: true,
	}); err != nil {
		t.Fatalf("upsert roNode: %v", err)
	}
	if _, err := hubStack.Hub.Store().UpsertNode(hub.NodeConfig{
		ID: rwNodeID, Name: "Perm-RW", BaseURL: rwStack.URL(), Token: "tok-rw-1",
		Transport: hub.TransportLAN, Enabled: true, ReadOnly: false,
	}); err != nil {
		t.Fatalf("upsert rwNode: %v", err)
	}
	WaitForNodeOnline(t, hubStack, roNodeID, false, 5*time.Second)
	WaitForNodeOnline(t, hubStack, rwNodeID, false, 5*time.Second)

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-Perm-Phone", "ios", false)

	// Distinct permission modes so GET reveals which node answered.
	roLS.Permissions = map[string]any{"ok": true, "mode": "strict", "preset": "strict"}
	rwLS.Permissions = map[string]any{"ok": true, "mode": "turbo", "preset": "turbo"}
	roLS.ResetRequests()
	rwLS.ResetRequests()

	// Unscoped GET honors -readonly-default (roNodeID).
	var permGet map[string]any
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/permissions", nil, &permGet); err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/permissions failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(roLS.RequestsFor("GetPermissionSettings")) == 0 || len(rwLS.RequestsFor("GetPermissionSettings")) != 0 {
		t.Fatalf("expected unscoped GET /gateway/permissions to hit roNode (-readonly-default) only, ro=%d rw=%d",
			len(roLS.RequestsFor("GetPermissionSettings")), len(rwLS.RequestsFor("GetPermissionSettings")))
	}

	// Explicit ?node=rwNodeID on GET overrides -readonly-default.
	roLS.ResetRequests()
	rwLS.ResetRequests()
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/permissions?node="+url.QueryEscape(rwNodeID), nil, &permGet); err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/permissions?node=rw failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(rwLS.RequestsFor("GetPermissionSettings")) == 0 || len(roLS.RequestsFor("GetPermissionSettings")) != 0 {
		t.Fatalf("expected GET ?node=rw to hit rwNode only, ro=%d rw=%d",
			len(roLS.RequestsFor("GetPermissionSettings")), len(rwLS.RequestsFor("GetPermissionSettings")))
	}

	// Explicit ReadOnly targets (?node=, ?mgy_node=, body.nodeId) on POST -> 403 with 0 LS hits.
	roLS.ResetRequests()
	rwLS.ResetRequests()
	for _, tc := range []struct {
		path string
		body map[string]any
	}{
		{"/gateway/permissions?node=" + url.QueryEscape(roNodeID), map[string]any{"mode": "auto"}},
		{"/gateway/permissions?mgy_node=" + url.QueryEscape(roNodeID), map[string]any{"mode": "auto"}},
		{"/gateway/permissions", map[string]any{"nodeId": roNodeID, "mode": "auto"}},
	} {
		code, body, err := client.DoJSON(http.MethodPost, tc.path, tc.body, nil)
		if err != nil || code != http.StatusForbidden {
			t.Fatalf("POST %s expected 403 on ReadOnly node, got code=%d err=%v body=%s", tc.path, code, err, string(body))
		}
	}
	if len(roLS.RequestsFor("UpdatePermissionSettings")) != 0 || len(rwLS.RequestsFor("UpdatePermissionSettings")) != 0 {
		t.Fatalf("expected 0 UpdatePermissionSettings calls on explicit ReadOnly POSTs")
	}

	// Unknown and headless local fail closed -> 404.
	for _, target := range []string{"unknown-node-t5", "local"} {
		code, body, err := client.DoJSON(http.MethodPost, "/gateway/permissions?node="+target, map[string]any{"mode": "auto"}, nil)
		if err != nil || code != http.StatusNotFound {
			t.Fatalf("POST /gateway/permissions?node=%s expected 404, got code=%d err=%v body=%s", target, code, err, string(body))
		}
	}

	// Unscoped POST broadcast skips ReadOnly roNode and hits rwNode only.
	roLS.ResetRequests()
	rwLS.ResetRequests()
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/permissions", map[string]any{"mode": "auto"}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("unscoped POST /gateway/permissions failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if len(roLS.RequestsFor("UpdatePermissionSettings")) != 0 || len(rwLS.RequestsFor("UpdatePermissionSettings")) != 1 {
		t.Fatalf("expected unscoped POST to skip roNode and hit rwNode once, got ro=%d rw=%d",
			len(roLS.RequestsFor("UpdatePermissionSettings")), len(rwLS.RequestsFor("UpdatePermissionSettings")))
	}

	// ActiveFilter set to roNode makes unscoped POST return 403 and GET hit roNode without touching rwNode.
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/hub/filter", map[string]any{"node_id": roNodeID}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("set hub filter failed: code=%d err=%v body=%s", code, err, string(body))
	}
	roLS.ResetRequests()
	rwLS.ResetRequests()
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/permissions", map[string]any{"mode": "auto"}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 when ActiveFilter targets ReadOnly node, got code=%d err=%v body=%s", code, err, string(body))
	}
	if len(roLS.RequestsFor("UpdatePermissionSettings")) != 0 || len(rwLS.RequestsFor("UpdatePermissionSettings")) != 0 {
		t.Fatalf("expected 0 UpdatePermissionSettings calls when filtered to ReadOnly node")
	}

	// Clear filter, mark all nodes ReadOnly -> unscoped POST returns 403.
	_, _, _ = client.DoJSON(http.MethodPost, "/gateway/hub/filter", map[string]any{"node_id": "all"}, nil)
	SetNodePolicy(t, hubStack, rwNodeID, true, nil)
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/permissions", map[string]any{"mode": "auto"}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 when all nodes ReadOnly, got code=%d err=%v body=%s", code, err, string(body))
	}
}

// 3. DenyPaths on cascade-scoped v1.3.0+ routes when workspaceUri is omitted (Bug C).
func TestTier5_DenyPathsCascadeScopedRoutesOmittedWorkspace(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-Deny-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-deny-sec",
	})

	nodeEnv := NewNodeEnv(t)
	secretDir := filepath.Join(nodeEnv.WorkspaceRoot, "secret")
	openDir := filepath.Join(nodeEnv.WorkspaceRoot, "open")
	_ = os.MkdirAll(secretDir, 0o755)
	_ = os.MkdirAll(openDir, 0o755)

	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "t5deny"})
	ls.AddCascade("cid-t5-secret", "Secret Cascade", secretDir, nil)
	ls.AddCascade("cid-t5-open", "Open Cascade", openDir, nil)

	_ = StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "T5-Deny-Tun",
		Env:       nodeEnv,
		MockLS:    ls,
		DenyPaths: []string{secretDir},
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-Deny-Phone", "ios", false)

	// Probe both cold (before warming GetAllCascadeTrajectories) and warm.
	for _, phase := range []string{"cold", "warm"} {
		if phase == "warm" {
			t5WarmCascadeIndex(t, client)
		}
		ls.ResetRequests()

		deniedCalls := []struct {
			name   string
			method string
			path   string
			body   any
		}{
			{"star", http.MethodPost, "/gateway/cascade/star", map[string]any{"cascadeId": "cid-t5-secret", "starred": true}},
			{"cascade/permissions", http.MethodPost, "/gateway/cascade/permissions", map[string]any{"cascadeId": "cid-t5-secret", "mode": "auto"}},
			{"proceed/dismiss", http.MethodPost, "/gateway/cascade/proceed/dismiss", map[string]any{"cascadeId": "cid-t5-secret", "totalSteps": 1}},
			{"artifacts/snapshots GET", http.MethodGet, "/gateway/artifacts/snapshots?cascadeId=cid-t5-secret", nil},
			{"artifacts/snapshots POST", http.MethodPost, "/gateway/artifacts/snapshots", map[string]any{"cascadeId": "cid-t5-secret"}},
			{"GetCascadeTrajectorySteps", http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectorySteps", map[string]any{"cascadeId": "cid-t5-secret"}},
		}
		for _, tc := range deniedCalls {
			code, body, err := client.DoJSON(tc.method, tc.path, tc.body, nil)
			if err != nil || code != http.StatusForbidden {
				t.Fatalf("[%s] %s expected 403 DenyPaths with omitted workspaceUri, got code=%d err=%v body=%s",
					phase, tc.name, code, err, string(body))
			}
		}
		if len(ls.RequestsFor("GetCascadeTrajectorySteps")) != 0 ||
			len(ls.RequestsFor("GetArtifactSnapshots")) != 0 ||
			len(ls.RequestsFor("UpdatePermissionSettings")) != 0 {
			t.Fatalf("[%s] expected 0 target LS calls for denied cascade", phase)
		}
	}

	// Positive control: open cascade on the same node succeeds (200).
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/gateway/cascade/star", map[string]any{"cascadeId": "cid-t5-open", "starred": true}},
		{http.MethodPost, "/gateway/cascade/permissions", map[string]any{"cascadeId": "cid-t5-open", "mode": "auto"}},
		{http.MethodPost, "/gateway/cascade/proceed/dismiss", map[string]any{"cascadeId": "cid-t5-open", "totalSteps": 1}},
		{http.MethodGet, "/gateway/artifacts/snapshots?cascadeId=cid-t5-open", nil},
		{http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectorySteps", map[string]any{"cascadeId": "cid-t5-open"}},
	} {
		code, body, err := client.DoJSON(tc.method, tc.path, tc.body, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("open cascade %s %s failed: code=%d err=%v body=%s", tc.method, tc.path, code, err, string(body))
		}
	}
}

// 4. hub_routes.json corrupt JSON recovery, missing directory recreation, concurrent flush, and zero .tmp leftovers.
func TestTier5_HubRoutesCorruptJSONMissingDirAndConcurrentFlush(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	routesFile := filepath.Join(hubEnv.DataDir, "hub_routes.json")
	if err := os.WriteFile(routesFile, []byte("{corrupt-json-garbage"), 0o600); err != nil {
		t.Fatalf("seed corrupt hub_routes.json: %v", err)
	}

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-Routes-Hub",
		Headless:      true,
		HubSecret:     "t5-routes-sec",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1 * time.Second,
		ProbeInterval: 10 * time.Second,
	})
	nodeEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "t5rt"})
	ls.AddCascade("cid-t5-rt-1", "Route 1", nodeEnv.WorkspaceRoot, nil)
	ls.Sidecars = []map[string]any{
		{"id": "sc-t5-1", "name": "DemoSidecar", "webPort": ls.SidecarUIServer.Listener.Addr().(*net.TCPAddr).Port},
	}
	node := StartLANNode(t, hubStack, NodeStackOptions{Name: "T5-Routes-Node", Env: nodeEnv, MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-Routes-Phone", "ios", false)

	// Delete DataDir before concurrent operations to exercise MkdirAll + flush recovery.
	if err := os.RemoveAll(hubEnv.DataDir); err != nil {
		t.Fatalf("RemoveAll DataDir: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, _ = client.DoJSON(http.MethodPost, "/gateway/cascade/new", map[string]any{
				"nodeId":       node.NodeID,
				"workspaceUri": "file://" + filepath.ToSlash(nodeEnv.WorkspaceRoot),
			}, nil)
			_, _, _ = client.DoJSON(http.MethodPost, "/gateway/terminal/create", map[string]any{
				"nodeId": node.NodeID,
				"cwd":    nodeEnv.WorkspaceRoot,
			}, nil)
		}(i)
	}
	wg.Wait()

	// Warm existing cascade and fetch sidecar UI to index sidecar route.
	t5WarmCascadeIndex(t, client)
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/sidecar-ui/sc-t5-1/?node="+url.QueryEscape(node.NodeID), nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("sidecar-ui warm failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// Wait past 1s debounce flush, then restart HubStack (forcing final flush on Stop + reload on Start).
	time.Sleep(1200 * time.Millisecond)
	restarted := RestartHubStack(t, hubStack, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-Routes-Hub",
		Headless:      true,
		HubSecret:     "t5-routes-sec",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1 * time.Second,
		ProbeInterval: 10 * time.Second,
	})
	_ = restarted

	entries, err := os.ReadDir(hubEnv.DataDir)
	if err != nil {
		t.Fatalf("ReadDir DataDir after restart: %v", err)
	}
	var sawRoutes bool
	for _, ent := range entries {
		if strings.Contains(ent.Name(), ".tmp") {
			t.Fatalf("unexpected leftover temp file in DataDir: %s", ent.Name())
		}
		if ent.Name() == "hub_routes.json" {
			sawRoutes = true
		}
	}
	if !sawRoutes {
		t.Fatalf("expected hub_routes.json persisted after restart")
	}
	rawRoutes, err := os.ReadFile(routesFile)
	if err != nil {
		t.Fatalf("read hub_routes.json: %v", err)
	}
	var parsedRoutes map[string]any
	if err := json.Unmarshal(rawRoutes, &parsedRoutes); err != nil {
		t.Fatalf("expected valid JSON in hub_routes.json, got %v (%s)", err, string(rawRoutes))
	}
	cascades, _ := parsedRoutes["cascades"].(map[string]any)
	if cascades["cid-t5-rt-1"] != node.NodeID {
		t.Fatalf("expected cid-t5-rt-1 -> %s persisted in hub_routes.json, got %v", node.NodeID, cascades)
	}
}

// 5. EncodeNodePath / DecodeNodePath edge cases + literal "proj [v2]" directories (Bug D).
func TestTier5_EncodeDecodeNodePathAndLiteralTagDirectories(t *testing.T) {
	// Edge path encoding/decoding cases.
	for _, p := range []string{
		"/Users/alice/项目 [a]",
		"/Users/alice/my repo/sub dir",
		`C:\Users\Dev\Work [v1]\app`,
		"/repo/[nested]/app",
	} {
		enc := hub.EncodeNodePath("node-9", p)
		nid, clean, ok := hub.DecodeNodePath(enc)
		if !ok || nid != "node-9" || clean != p {
			t.Fatalf("round-trip failed for %q -> %q: nid=%q clean=%q ok=%v", p, enc, nid, clean, ok)
		}
	}
	if got := hub.EncodeNodePath("node-9", ""); got != "" {
		t.Fatalf("EncodeNodePath empty path = %q", got)
	}

	// Single local Hub (non-headless, 0 remote nodes): literal directory "proj [v2]" must NOT 404 unknown node: v2.
	localEnv := NewIsolatedEnv(t)
	literalDir := filepath.Join(localEnv.WorkspaceRoot, "proj [v2]")
	if err := os.MkdirAll(filepath.Join(literalDir, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir literalDir: %v", err)
	}
	localLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: localEnv.WorkspaceRoot, NodeTag: "t5loc"})
	localHub := StartHubStack(t, GatewayStackOptions{
		Env:            localEnv,
		Name:           "T5-Local-Literal",
		Headless:       false,
		ListenLoopback: true,
		MockLS:         localLS,
	})

	client := localHub.NewClient()
	client.PairViaSessionAndCode(t, localEnv.AdminToken, "T5-Literal-Phone", "ios", false)

	code, body, err := client.DoJSON(http.MethodGet, "/gateway/fs/dirs?path="+url.QueryEscape(literalDir), nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/fs/dirs on literal [v2] dir failed: code=%d err=%v body=%s", code, err, string(body))
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/fs/mkdir", map[string]any{
		"parentPath": literalDir,
		"name":       "created",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/fs/mkdir on literal [v2] dir failed: code=%d err=%v body=%s", code, err, string(body))
	}
	localLS.ResetRequests()
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/terminal/create", map[string]any{
		"cwd": literalDir,
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/terminal/create on literal [v2] dir failed: code=%d err=%v body=%s", code, err, string(body))
	}
	termReqs := localLS.RequestsFor("CreateTerminal")
	if len(termReqs) != 1 || !strings.Contains(string(termReqs[0].Body), "proj [v2]") {
		t.Fatalf("expected literal 'proj [v2]' preserved to CreateTerminal, got %+v", termReqs)
	}

	// Multi-node Hub with explicit ?node= / body.nodeId also preserves literal "proj [v2]" on the target node.
	multiEnv := NewIsolatedEnv(t)
	multiHub := StartHubStack(t, GatewayStackOptions{
		Env:       multiEnv,
		Name:      "T5-Multi-Literal",
		Headless:  true,
		HubSecret: "t5-multi-lit",
	})
	nodeEnv := NewNodeEnv(t)
	multiTagDir := filepath.Join(nodeEnv.WorkspaceRoot, "proj [v2]")
	_ = os.MkdirAll(multiTagDir, 0o755)
	multiLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "t5mlit"})
	node := StartLANNode(t, multiHub, NodeStackOptions{Name: "T5-Lit-Node", Env: nodeEnv, MockLS: multiLS})

	mc := multiHub.NewClient()
	mc.PairViaSessionAndCode(t, multiEnv.AdminToken, "T5-MultiLit-Phone", "ios", false)
	code, body, err = mc.DoJSON(http.MethodGet, "/gateway/fs/dirs?node="+url.QueryEscape(node.NodeID)+"&path="+url.QueryEscape(multiTagDir), nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("multi-node explicit ?node= GET /gateway/fs/dirs on literal [v2] dir failed: code=%d err=%v body=%s", code, err, string(body))
	}
	multiLS.ResetRequests()
	code, body, err = mc.DoJSON(http.MethodPost, "/gateway/terminal/create", map[string]any{
		"nodeId": node.NodeID,
		"cwd":    multiTagDir,
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("multi-node explicit nodeId POST /gateway/terminal/create on literal [v2] failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if reqs := multiLS.RequestsFor("CreateTerminal"); len(reqs) != 1 || !strings.Contains(string(reqs[0].Body), "proj [v2]") {
		t.Fatalf("expected multi-node explicit CreateTerminal to preserve 'proj [v2]', got %+v", reqs)
	}
}

// 6. /gateway/slash-commands concurrent multi-device focus switching, DeleteCascadeTrajectory clearing, malformed POST body, and ReadOnly fallback.
func TestTier5_SlashCommandsDeviceFocusLRUTTLAndConcurrentMultiDevice(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-Slash-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-slash-sec",
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "alpha"})
	lsA.AddCascade("cid-alpha-1", "Alpha Chat", "", nil)
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "Alpha", MockLS: lsA, ReadOnly: true})

	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "beta"})
	lsB.AddCascade("cid-beta-1", "Beta Chat", "", nil)
	nodeB := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Beta", MockLS: lsB})

	c1 := hubStack.NewClient()
	c1.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-Slash-Dev1", "ios", false)
	c2 := hubStack.NewClient()
	c2.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-Slash-Dev2", "android", false)
	t5WarmCascadeIndex(t, c1)

	// ReadOnly nodeA focus still serves /gateway/slash-commands (isReadOnlyHubRPC).
	if code, body, err := c1.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", map[string]any{
		"cascadeId": "cid-alpha-1",
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("focus ReadOnly nodeA failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var scResp struct {
		Commands []proxy.SlashCommandOption `json:"commands"`
	}
	if code, body, err := c1.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &scResp); err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/slash-commands on ReadOnly focus failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var sawAlpha bool
	for _, cmd := range scResp.Commands {
		if cmd.Name == "my-skill-alpha" {
			sawAlpha = true
		}
	}
	if !sawAlpha {
		t.Fatalf("expected my-skill-alpha on ReadOnly focused node %s, got %+v", nodeA.NodeID, scResp.Commands)
	}

	// Malformed JSON POST body to /gateway/slash-commands does not crash and serves valid commands.
	resp, rawBody, err := c1.Do(http.MethodPost, "/gateway/slash-commands", []byte(`{"bad-json`), map[string]string{"Content-Type": "application/json"})
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(rawBody), "my-skill-alpha") {
		t.Fatalf("malformed POST /gateway/slash-commands failed: resp=%v err=%v body=%s", resp, err, string(rawBody))
	}

	// DeleteCascadeTrajectory on nodeB after c2 focuses cid-beta-1 clears focus -> c2 aggregates both nodes.
	if code, body, err := c2.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", map[string]any{
		"cascadeId": "cid-beta-1",
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("focus nodeB failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c2.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/DeleteCascadeTrajectory", map[string]any{
		"cascadeId": "cid-beta-1",
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("DeleteCascadeTrajectory failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := c2.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &scResp); err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/slash-commands after delete failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var sawAlphaAgg, sawBetaAgg bool
	for _, cmd := range scResp.Commands {
		if cmd.Name == "my-skill-alpha" {
			sawAlphaAgg = true
		}
		if cmd.Name == "my-skill-beta" {
			sawBetaAgg = true
		}
	}
	if !sawAlphaAgg || !sawBetaAgg {
		t.Fatalf("expected aggregated commands from both %s and %s after delete, got %+v", nodeA.NodeID, nodeB.NodeID, scResp.Commands)
	}

	// 16-goroutine concurrent focus switching + /gateway/slash-commands under -race.
	lsB.AddCascade("cid-beta-2", "Beta Chat 2", "", nil)
	t5WarmCascadeIndex(t, c1)
	var wg sync.WaitGroup
	var errCount atomic.Int32
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cli := c1.Clone()
			cid := "cid-alpha-1"
			if idx%2 == 1 {
				cid = "cid-beta-2"
			}
			for iter := 0; iter < 5; iter++ {
				if sc, _, e := cli.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", map[string]any{
					"cascadeId": cid,
				}, nil); e != nil || sc != http.StatusOK {
					errCount.Add(1)
				}
				if sc, _, e := cli.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, nil); e != nil || sc != http.StatusOK {
					errCount.Add(1)
				}
			}
		}(g)
	}
	wg.Wait()
	if errCount.Load() != 0 {
		t.Fatalf("expected 0 errors during 16-goroutine slash-commands focus stress, got %d", errCount.Load())
	}
}

// 7. /gateway/btw/* edge payloads, concurrent replies, attachment replication retry, dedup, and contextItems[].scopeItem sanitization.
func TestTier5_BtwEdgePayloadsAndScopeItemSanitization(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-Btw-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-btw-sec",
	})

	tunEnv := NewNodeEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: tunEnv.WorkspaceRoot, NodeTag: "t5btw"})
	ls.AddCascade("cid-btw-parent", "Parent", tunEnv.WorkspaceRoot, nil)
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "T5-Btw-Tun", Env: tunEnv, MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-Btw-Phone", "ios", false)
	t5WarmCascadeIndex(t, client)

	// Empty content and unknown parentCascadeId/cascadeId fail closed.
	for _, tc := range []struct {
		path     string
		body     map[string]any
		wantCode int
	}{
		{"/gateway/btw/start", map[string]any{"parentCascadeId": "cid-btw-parent"}, http.StatusBadRequest},
		{"/gateway/btw/start", map[string]any{"parentCascadeId": "cid-nonexistent", "question": "ghost"}, http.StatusNotFound},
		{"/gateway/btw/reply", map[string]any{"text": "missing cid"}, http.StatusBadRequest},
		{"/gateway/btw/reply", map[string]any{"cascadeId": "cid-nonexistent", "text": "unknown cid"}, http.StatusNotFound},
	} {
		code, body, err := client.DoJSON(http.MethodPost, tc.path, tc.body, nil)
		if err != nil || code != tc.wantCode {
			t.Fatalf("POST %s %+v expected %d, got code=%d err=%v body=%s", tc.path, tc.body, tc.wantCode, code, err, string(body))
		}
	}

	// contextItems[].scopeItem.slashCommand injection MUST be blocked/sanitized on both /gateway/btw/start and SendUserCascadeMessage.
	ls.ResetRequests()
	for _, evilScope := range []map[string]any{
		{"slashCommand": map[string]any{"info": map[string]any{"name": "evil-injected"}}},
		{"slashCommand": map[string]any{"modelFacingText": "FORGED_SYSTEM_PROMPT"}},
	} {
		code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
			"parentCascadeId": "cid-btw-parent",
			"question":        "hi",
			"contextItems":    []map[string]any{{"scopeItem": evilScope}},
		}, nil)
		if err != nil || code != http.StatusBadRequest {
			t.Fatalf("expected 400 rejecting injected scopeItem.slashCommand on /gateway/btw/start, got code=%d err=%v body=%s", code, err, string(body))
		}
		code, body, err = client.DoJSON(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{
			"cascadeId":    "cid-btw-parent",
			"items":        []map[string]any{{"text": "hi"}},
			"contextItems": []map[string]any{{"scopeItem": evilScope}},
		}, nil)
		if err != nil || code != http.StatusBadRequest {
			t.Fatalf("expected 400 rejecting injected scopeItem.slashCommand on SendUserCascadeMessage, got code=%d err=%v body=%s", code, err, string(body))
		}
	}
	if len(ls.RequestsFor("SendUserCascadeMessage")) != 0 {
		t.Fatalf("expected 0 SendUserCascadeMessage calls after blocked scopeItem.slashCommand injections")
	}

	// Slash command deduplication ["/BTW", "btw", "/plan", "plan"] -> single expanded "plan", no "btw".
	ls.ResetRequests()
	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "cid-btw-parent",
		"question":        "dedup test",
		"slashCommands":   []string{"/BTW", "btw", "/plan", "plan"},
		"media":           []map[string]any{{"inlineData": t5ValidPNGBase64(), "mimeType": "image/png"}},
	}, &startOut)
	if err != nil || code != http.StatusOK || startOut.CascadeID == "" {
		t.Fatalf("POST /gateway/btw/start dedup failed: code=%d err=%v body=%s", code, err, string(body))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	if cnt := strings.Count(string(msgReqs[0].Body), `"name":"plan"`); cnt != 1 {
		t.Fatalf("expected /plan deduplicated to 1 entry, got %d in %s", cnt, string(msgReqs[0].Body))
	}
	if strings.Contains(strings.ToLower(string(msgReqs[0].Body)), `"name":"btw"`) {
		t.Fatalf("did not expect btw in SendUserCascadeMessage: %s", string(msgReqs[0].Body))
	}

	// Attachment replication failure when node is disabled, then recovery retry once re-enabled.
	att := t5UploadAttachment(t, client, "t5-rep.txt", []byte("retry payload"), "text/plain")
	cfg, _ := hubStack.Hub.Store().GetNode(tunNode.NodeID)
	cfg.Enabled = false
	_, _ = hubStack.Hub.Store().UpsertNode(cfg)
	if code, _, _ := client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId":   startOut.CascadeID,
		"text":        "disabled fail",
		"attachments": []map[string]any{{"id": att.ID}},
	}, nil); code != http.StatusForbidden {
		t.Fatalf("expected 403 while node disabled, got %d", code)
	}
	cfg.Enabled = true
	_, _ = hubStack.Hub.Store().UpsertNode(cfg)
	WaitForNodeOnline(t, hubStack, tunNode.NodeID, true, 5*time.Second)

	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId":   startOut.CascadeID,
		"text":        "retry ok",
		"attachments": []map[string]any{{"id": att.ID}},
	}, nil); err != nil || code != http.StatusOK {
		t.Fatalf("retry /gateway/btw/reply failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// 12 concurrent /gateway/btw/reply calls under -race.
	var wg sync.WaitGroup
	var replyErrs atomic.Int32
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sc, _, rErr := client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
				"cascadeId": startOut.CascadeID,
				"text":      fmt.Sprintf("concurrent-%d", idx),
			}, nil)
			if rErr != nil || sc != http.StatusOK {
				replyErrs.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if replyErrs.Load() != 0 {
		t.Fatalf("expected 0 errors across concurrent /gateway/btw/reply calls, got %d", replyErrs.Load())
	}
}

// 8. E2EE WS close code 4404 & non-101 HTTP 400 mapping + hostcheck.go edge origin matrix (Bug E + hostcheck).
func TestTier5_E2EEWSCloseCode4404AndHostCheckOriginMatrix(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-E2EE-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ForceE2EE:     true,
		SimulateRelay: true,
		HubSecret:     "t5-e2ee-sec",
	})

	tunLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "t5e2"})
	tunLS.SetHandler("/voice/ws", http.NotFound)
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "T5-E2EE-Tun", MockLS: tunLS})

	codeStr, err := hubStack.IssuePairingCode()
	if err != nil {
		t.Fatalf("IssuePairingCode: %v", err)
	}
	client := hubStack.NewClient()
	if _, err := client.PairEncrypted(codeStr, "T5-E2EE-Phone", "ios", hubStack.E2EEID.PublicKeyB64()); err != nil {
		t.Fatalf("PairEncrypted: %v", err)
	}

	// 1. /voice/ws 4404 close frame forwarded cleanly over /api/v1/e2ee/ws + yamux tunnel.
	e2eeVoice, resp, err := client.DialE2EEWS("/voice/ws?node="+url.QueryEscape(tunNode.NodeID), map[string]string{
		"Sec-WebSocket-Protocol": "jetski-voice-proto",
	}, true, false)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("DialE2EEWS /voice/ws failed: %v", err)
	}
	defer e2eeVoice.Close()
	mt, frame, err := e2eeVoice.ReadMessage()
	if err != nil || mt != websocket.BinaryMessage || len(frame) == 0 {
		t.Fatalf("expected binary failure frame before 4404 close, got mt=%d len=%d err=%v", mt, len(frame), err)
	}
	_, _, closeErr := e2eeVoice.ReadMessage()
	if !websocket.IsCloseError(closeErr, 4404) {
		t.Fatalf("expected E2EE WS close code 4404 (not 1006), got %v", closeErr)
	}

	// 2. Non-101 HTTP 400 (/gateway/terminal/stream without terminalId) maps to 4400 (not 1011 upstream_ws_failed).
	e2eeTerm, resp2, err := client.DialE2EEWS("/gateway/terminal/stream?node="+url.QueryEscape(tunNode.NodeID), nil, true, false)
	if resp2 != nil && resp2.Body != nil {
		_ = resp2.Body.Close()
	}
	if err != nil {
		t.Fatalf("DialE2EEWS /gateway/terminal/stream failed: %v", err)
	}
	defer e2eeTerm.Close()
	_, _, termErr := e2eeTerm.ReadMessage()
	if !websocket.IsCloseError(termErr, 4400) {
		t.Fatalf("expected E2EE WS close code 4400 for HTTP 400 rejection (not 1011), got %v", termErr)
	}

	// 3. hostcheck.go & IsAllowedOrigin edge matrix.
	t.Setenv("MULTIGRAVITY_ALLOWED_ORIGINS", "https://hub.example.com:443,HTTP://LEGACY.EXAMPLE.COM:80")
	matrix := []struct {
		name   string
		origin string
		host   string
		want   bool
	}{
		{"https_443_default", "https://rp.example.com:443", "rp.example.com", true},
		{"https_uppercase", "HTTPS://RP.EXAMPLE.COM", "rp.example.com:443", true},
		{"ipv6_uppercase", "https://[2001:DB8::1]:8443", "[2001:db8::1]:8443", true},
		{"trailing_dot", "https://app.example.com.", "app.example.com", true},
		{"https_port80_mismatch", "https://other.example.com:80", "other.example.com", false},
		{"http_port443_mismatch", "http://other.example.com:443", "other.example.com", false},
		{"allowed_env_https", "https://hub.example.com", "127.0.0.1:58900", true},
		{"allowed_env_http_upper", "http://legacy.example.com", "127.0.0.1:58900", true},
	}
	for _, tc := range matrix {
		t.Run(tc.name, func(t *testing.T) {
			rPost := httptest.NewRequest(http.MethodPost, "/gateway/hub/filter", nil)
			rPost.Host = tc.host
			rPost.Header.Set("Origin", tc.origin)
			if got := auth.CookieWriteCSRFOK(rPost); got != tc.want {
				t.Fatalf("CookieWriteCSRFOK(origin=%q, host=%q) = %v, want %v", tc.origin, tc.host, got, tc.want)
			}
			rWS := httptest.NewRequest(http.MethodGet, "/gateway/events", nil)
			rWS.Host = tc.host
			rWS.Header.Set("Origin", tc.origin)
			if got := auth.CookieWSOriginOK(rWS); got != tc.want {
				t.Fatalf("CookieWSOriginOK(origin=%q, host=%q) = %v, want %v", tc.origin, tc.host, got, tc.want)
			}
		})
	}
	if !proxy.IsAllowedOrigin("https://hub.example.com", "127.0.0.1:58900") {
		t.Fatalf("expected proxy.IsAllowedOrigin to allow dynamic MULTIGRAVITY_ALLOWED_ORIGINS")
	}
	if !proxy.IsAllowedOrigin("HTTP://LEGACY.EXAMPLE.COM", "127.0.0.1:58900") {
		t.Fatalf("expected proxy.IsAllowedOrigin to allow uppercase HTTP://LEGACY.EXAMPLE.COM")
	}
}

// 9. /api/v1/files/{content,raw} DenyPaths (explicit ?node=, ?mgy_node=, EncodeNodePath, unscoped, parallel probe, cascade_id) & unknown ?node= 404.
func TestTier5_CrossNodeFilesDenyPathsAndExplicitUnknownNode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-Files-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-files-sec",
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   900 * time.Millisecond,
	})

	envA := NewNodeEnv(t)
	secretDirA := filepath.Join(envA.WorkspaceRoot, "secret")
	openDirA := filepath.Join(envA.WorkspaceRoot, "open")
	_ = os.MkdirAll(secretDirA, 0o755)
	_ = os.MkdirAll(openDirA, 0o755)
	secretFileA := filepath.Join(secretDirA, "secret.txt")
	openFileA := filepath.Join(openDirA, "open.txt")
	_ = os.WriteFile(secretFileA, []byte("TOP_SECRET_FILE_A"), 0o600)
	_ = os.WriteFile(openFileA, []byte("OPEN_FILE_A"), 0o600)

	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envA.WorkspaceRoot, NodeTag: "t5fa"})
	lsA.AddCascade("cid-t5f-secret", "Secret A", secretDirA, nil)
	lsA.AddCascade("cid-t5f-open", "Open A", openDirA, nil)
	nodeA := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "T5-Files-A",
		Env:       envA,
		MockLS:    lsA,
		DenyPaths: []string{secretDirA},
	})

	envB := NewNodeEnv(t)
	openDirB := filepath.Join(envB.WorkspaceRoot, "open-b")
	_ = os.MkdirAll(openDirB, 0o755)
	openFileB := filepath.Join(openDirB, "open-b.txt")
	_ = os.WriteFile(openFileB, []byte("OPEN_FILE_B"), 0o600)

	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot, NodeTag: "t5fb"})
	lsB.AddCascade("cid-t5f-open-b", "Open B", openDirB, nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{
		Name:   "T5-Files-B",
		Env:    envB,
		MockLS: lsB,
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-Files-Phone", "ios", false)

	secretURI := "file://" + filepath.ToSlash(secretFileA)
	openURI := "file://" + filepath.ToSlash(openFileA)
	openBURI := "file://" + filepath.ToSlash(openFileB)

	// Cold workspaceIndex: explicit ?node=, ?mgy_node=, EncodeNodePath, and unscoped parallel probe MUST all block DenyPaths -> 403.
	deniedPaths := []string{
		"/api/v1/files/content?node=" + url.QueryEscape(nodeA.NodeID) + "&uri=" + url.QueryEscape(secretURI),
		"/api/v1/files/raw?node=" + url.QueryEscape(nodeA.NodeID) + "&uri=" + url.QueryEscape(secretURI),
		"/api/v1/files/content?mgy_node=" + url.QueryEscape(nodeA.NodeID) + "&uri=" + url.QueryEscape(secretURI),
		"/api/v1/files/content?uri=" + url.QueryEscape(secretURI+"?mgy_node="+nodeA.NodeID),
		"/api/v1/files/content?uri=" + url.QueryEscape(hub.EncodeNodePath(nodeA.NodeID, secretFileA)),
		"/api/v1/files/raw?uri=" + url.QueryEscape(hub.EncodeNodePath(nodeA.NodeID, secretFileA)),
		"/api/v1/files/content?uri=" + url.QueryEscape(secretURI),
		"/api/v1/files/raw?uri=" + url.QueryEscape(secretURI),
		"/api/v1/files/content?node=" + url.QueryEscape(nodeA.NodeID) + "&uri=" + url.QueryEscape(openURI) + "&cascade_id=cid-t5f-secret",
	}
	for _, path := range deniedPaths {
		resp, body, err := client.Do(http.MethodGet, path, nil, nil)
		if err != nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET %s expected 403 DenyPaths, got status=%v err=%v body=%s", path, resp, err, string(body))
		}
		if strings.Contains(string(body), "TOP_SECRET_FILE_A") {
			t.Fatalf("GET %s leaked secret content: %s", path, string(body))
		}
	}

	// Unknown explicit ?node=ghost-node MUST fail closed with 404 (never probe Node B).
	for _, path := range []string{
		"/api/v1/files/content?node=ghost-node&uri=" + url.QueryEscape(openBURI),
		"/api/v1/files/raw?mgy_node=ghost-node&uri=" + url.QueryEscape(openBURI),
	} {
		resp, body, err := client.Do(http.MethodGet, path, nil, nil)
		if err != nil || resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s expected 404 fail-closed, got status=%v err=%v body=%s", path, resp, err, string(body))
		}
	}

	// Positive controls: allowed files on Node A (including EncodeNodePath) and Node B (unscoped probe) return 200.
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/api/v1/files/content?node=" + url.QueryEscape(nodeA.NodeID) + "&uri=" + url.QueryEscape(openURI), "OPEN_FILE_A"},
		{"/api/v1/files/raw?uri=" + url.QueryEscape(hub.EncodeNodePath(nodeA.NodeID, openFileA)), "OPEN_FILE_A"},
		{"/api/v1/files/content?uri=" + url.QueryEscape(openBURI), "OPEN_FILE_B"},
	} {
		resp, body, err := client.Do(http.MethodGet, tc.path, nil, nil)
		if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), tc.want) {
			t.Fatalf("GET %s expected 200 containing %q, got resp=%v err=%v body=%s", tc.path, tc.want, resp, err, string(body))
		}
	}

	// Warm cascadeIndex + workspaceIndex, then verify cascade_id-matched and workspace-matched paths also enforce DenyPaths -> 403.
	t5WarmCascadeIndex(t, client)
	resp, body, err := client.Do(http.MethodGet, "/api/v1/files/content?uri="+url.QueryEscape(openURI)+"&cascade_id=cid-t5f-secret", nil, nil)
	if err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cascade_id=cid-t5f-secret on /api/v1/files/content, got resp=%v err=%v body=%s", resp, err, string(body))
	}
}

// 10. Cold-cache DenyPaths enforcement under >listTimeout (1.8s) tunnel latency and fail-closed on lookup failure.
func TestTier5_ColdCacheDenyPathsTunnelLatencyAndFailClosed(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-ColdDeny-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-cold-deny-sec",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	nodeEnv := NewNodeEnv(t)
	secretDir := filepath.Join(nodeEnv.WorkspaceRoot, "secret")
	openDir := filepath.Join(nodeEnv.WorkspaceRoot, "open")
	_ = os.MkdirAll(secretDir, 0o755)
	_ = os.MkdirAll(openDir, 0o755)

	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "t5cd"})
	ls.AddCascade("cid-t5-cold-secret", "Cold Secret", secretDir, nil)
	ls.AddCascade("cid-t5-cold-open", "Cold Open", openDir, nil)
	ls.AddCascade("cid-t5-cold-err", "Cold Err", secretDir, nil)
	ls.AddHiddenSubagent("sub-t5-cold-secret", "cid-t5-cold-secret", "Cold Hidden Secret", secretDir)

	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "T5-ColdDeny-Tun",
		Env:       nodeEnv,
		MockLS:    ls,
		DenyPaths: []string{secretDir},
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-ColdDeny-Phone", "ios", false)

	// Warm cascadeIndex and persist hub_routes.json, then restart Hub so cascadeIndex is warm
	// while in-memory cascadeWorkspaces is completely cold.
	t5WarmCascadeIndex(t, client)
	time.Sleep(1200 * time.Millisecond)

	tunNode.Stack.Stop()
	hubStack = RestartHubStack(t, hubStack, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-ColdDeny-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-cold-deny-sec",
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "T5-ColdDeny-Tun",
		Env:       nodeEnv,
		MockLS:    ls,
		DenyPaths: []string{secretDir},
	})
	rc := hubStack.NewClient()
	rc.Token = client.Token
	rc.DeviceID = client.DeviceID
	client = rc

	// Inject 1.8s (>1.0s listTimeout & >1.3s listClient.Timeout) latency on trajectory lookups.
	ls.SetDelay("GetAllCascadeTrajectories", 1800*time.Millisecond)
	ls.SetDelay("GetCascadeTrajectory", 1800*time.Millisecond)
	t.Cleanup(func() {
		ls.SetDelay("GetAllCascadeTrajectories", 0)
		ls.SetDelay("GetCascadeTrajectory", 0)
	})

	// 1. Cold-cache DenyPaths under 1.8s tunnel latency MUST still block with 403 (0 UpdateConversationAnnotations calls).
	ls.ResetRequests()
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/cascade/star", map[string]any{
		"cascadeId": "cid-t5-cold-secret",
		"starred":   true,
	}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on cold-cache DenyPaths under 1.8s tunnel latency, got code=%d err=%v body=%s", code, err, string(body))
	}
	if len(ls.RequestsFor("UpdateConversationAnnotations")) != 0 {
		t.Fatalf("expected 0 UpdateConversationAnnotations calls on denied cold-cache star")
	}

	// 2. Open cascade on the same slow tunnel node MUST succeed (200) via tunnel-safe timeout (>=5s).
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/cascade/star", map[string]any{
		"cascadeId": "cid-t5-cold-open",
		"starred":   true,
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 on cold-cache open cascade under 1.8s tunnel latency, got code=%d err=%v body=%s", code, err, string(body))
	}

	// 3. When GetAllCascadeTrajectories fails (500), GetCascadeTrajectory gets its own fresh timeout and still enforces DenyPaths (403).
	ls.SetDelay("GetAllCascadeTrajectories", 0)
	ls.SetHandler("GetAllCascadeTrajectories", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "list error", http.StatusInternalServerError)
	})
	ls.ResetRequests()
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/cascade/star", map[string]any{
		"cascadeId": "sub-t5-cold-secret",
		"starred":   true,
	}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for hidden secret subagent when GetAllCascadeTrajectories errors, got code=%d err=%v body=%s", code, err, string(body))
	}
	if len(ls.RequestsFor("UpdateConversationAnnotations")) != 0 {
		t.Fatalf("expected 0 UpdateConversationAnnotations calls when hidden secret blocked")
	}

	// 4. When BOTH GetAllCascadeTrajectories and GetCascadeTrajectory fail on a DenyPaths node, fail closed (403) with 0 target calls.
	ls.SetDelay("GetCascadeTrajectory", 0)
	ls.SetHandler("GetCascadeTrajectory", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "trajectory lookup error", http.StatusInternalServerError)
	})
	ls.ResetRequests()
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/cascade/star", map[string]any{
		"cascadeId": "cid-t5-cold-err",
		"starred":   true,
	}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 fail-closed when remote workspace lookup fails on DenyPaths node, got code=%d err=%v body=%s", code, err, string(body))
	}
	if len(ls.RequestsFor("UpdateConversationAnnotations")) != 0 {
		t.Fatalf("expected 0 UpdateConversationAnnotations calls when lookup fails closed")
	}
}

// 11. POST /gateway/subagent/stop, POST /gateway/tasks/background/log, and GET /gateway/permissions?cascadeId=... DenyPaths enforcement.
func TestTier5_SubagentStopBackgroundTaskLogAndPermissionsCascadeIdDenyPaths(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-RouteDeny-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-routed-sec",
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	nodeEnv := NewNodeEnv(t)
	secretDir := filepath.Join(nodeEnv.WorkspaceRoot, "secret")
	openDir := filepath.Join(nodeEnv.WorkspaceRoot, "open")
	secretLogDir := filepath.Join(secretDir, ".system_generated", "tasks")
	openLogDir := filepath.Join(openDir, ".system_generated", "tasks")
	_ = os.MkdirAll(secretLogDir, 0o755)
	_ = os.MkdirAll(openLogDir, 0o755)
	secretLogFile := filepath.Join(secretLogDir, "task-secret.log")
	openLogFile := filepath.Join(openLogDir, "task-open.log")
	_ = os.WriteFile(secretLogFile, []byte("SECRET_TASK_LOG_LINE\n"), 0o600)
	_ = os.WriteFile(openLogFile, []byte("OPEN_TASK_LOG_LINE\n"), 0o600)

	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "t5rd"})
	ls.Permissions = map[string]any{"ok": true, "mode": "default", "globalPreset": "AGENT_PERMISSION_PRESET_DEFAULT"}
	ls.AddCascade("cid-t5-rd-secret", "Secret Parent", secretDir, nil)
	ls.AddCascade("cid-t5-rd-open", "Open Parent", openDir, nil)
	ls.AddSubagent("sub-t5-rd-secret", "cid-t5-rd-secret", "Secret Sub", secretDir)
	ls.AddHiddenSubagent("sub-t5-rd-hidden-secret", "cid-t5-rd-secret", "Hidden Secret Sub", secretDir)
	ls.AddSubagent("sub-t5-rd-open", "cid-t5-rd-open", "Open Sub", openDir)
	ls.BackgroundTasks = []map[string]any{
		{
			"conversationId": "cid-t5-rd-secret",
			"task": map[string]any{
				"taskId": "task-secret-1",
				"logUri": "file://" + filepath.ToSlash(secretLogFile),
			},
		},
		{
			"conversationId": "cid-t5-rd-open",
			"task": map[string]any{
				"taskId": "task-open-1",
				"logUri": "file://" + filepath.ToSlash(openLogFile),
			},
		},
	}

	_ = StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "T5-RouteDeny-Tun",
		Env:       nodeEnv,
		MockLS:    ls,
		DenyPaths: []string{secretDir},
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-RouteDeny-Phone", "ios", false)

	// 1. POST /gateway/subagent/stop blocked (403) on visible & hidden subagents in DenyPaths (cold & warm), allowed on open subagent (200).
	ls.ResetRequests()
	for _, subID := range []string{"sub-t5-rd-secret", "sub-t5-rd-hidden-secret"} {
		code, body, err := client.DoJSON(http.MethodPost, "/gateway/subagent/stop", map[string]any{
			"conversationId": subID,
		}, nil)
		if err != nil || code != http.StatusForbidden {
			t.Fatalf("POST /gateway/subagent/stop(%s) expected 403 DenyPaths, got code=%d err=%v body=%s", subID, code, err, string(body))
		}
	}
	if len(ls.RequestsFor("ForceStopCascadeTree")) != 0 {
		t.Fatalf("expected 0 ForceStopCascadeTree calls for denied subagents")
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/subagent/stop", map[string]any{
		"conversationId": "sub-t5-rd-open",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/subagent/stop(sub-t5-rd-open) expected 200, got code=%d err=%v body=%s", code, err, string(body))
	}

	// 2. POST /gateway/tasks/background/log blocked (403) on DenyPaths (by conversationId or logUri), allowed on open task (200).
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"by_conversationId", map[string]any{"conversationId": "cid-t5-rd-secret", "logUri": "file://" + filepath.ToSlash(openLogFile)}},
		{"by_logUri", map[string]any{"logUri": "file://" + filepath.ToSlash(secretLogFile)}},
	} {
		code, body, err := client.DoJSON(http.MethodPost, "/gateway/tasks/background/log", tc.body, nil)
		if err != nil || code != http.StatusForbidden {
			t.Fatalf("POST /gateway/tasks/background/log (%s) expected 403 DenyPaths, got code=%d err=%v body=%s", tc.name, code, err, string(body))
		}
		if strings.Contains(string(body), "SECRET_TASK_LOG_LINE") {
			t.Fatalf("background task log leaked secret content: %s", string(body))
		}
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/tasks/background/log", map[string]any{
		"conversationId": "cid-t5-rd-open",
		"logUri":         "file://" + filepath.ToSlash(openLogFile),
	}, nil)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), "OPEN_TASK_LOG_LINE") {
		t.Fatalf("POST /gateway/tasks/background/log open task failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// 3. GET /gateway/permissions?cascadeId=... enforces DenyPaths (403) while open cascadeId & unscoped GET succeed (200).
	ls.ResetRequests()
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/permissions?cascadeId=cid-t5-rd-secret", nil, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("GET /gateway/permissions?cascadeId=cid-t5-rd-secret expected 403 DenyPaths, got code=%d err=%v body=%s", code, err, string(body))
	}
	if len(ls.RequestsFor("GetPermissionSettings")) != 0 {
		t.Fatalf("expected 0 GetPermissionSettings calls for denied cascadeId")
	}
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/permissions?cascadeId=cid-t5-rd-open", nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/permissions?cascadeId=cid-t5-rd-open expected 200, got code=%d err=%v body=%s", code, err, string(body))
	}
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/permissions", nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("unscoped GET /gateway/permissions expected 200, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func t5MuxOpenFrame(id uint32, rpcPath string, body []byte) []byte {
	meta, _ := json.Marshal(map[string]any{
		"path":    rpcPath,
		"headers": map[string]string{"Content-Type": "application/json"},
	})
	payload := make([]byte, 4, 4+len(meta)+len(body))
	binary.BigEndian.PutUint32(payload[:4], uint32(len(meta)))
	payload = append(payload, meta...)
	payload = append(payload, body...)

	frame := make([]byte, 5+len(payload))
	frame[0] = 1 // muxOpen
	binary.BigEndian.PutUint32(frame[1:5], id)
	copy(frame[5:], payload)
	return frame
}

func t5ReadMuxFrame(t *testing.T, conn *websocket.Conn, wantStreamID uint32) (typ byte, status int, body []byte, errText string) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var out bytes.Buffer
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("mux read failed: %v", err)
		}
		if len(msg) < 5 {
			continue
		}
		sid := binary.BigEndian.Uint32(msg[1:5])
		if sid != wantStreamID {
			t.Fatalf("unexpected stream id %d (want %d)", sid, wantStreamID)
		}
		switch msg[0] {
		case 4: // muxHead
			var hdr struct {
				Status int `json:"status"`
			}
			_ = json.Unmarshal(msg[5:], &hdr)
			status = hdr.Status
		case 5: // muxChunk
			out.Write(msg[5:])
		case 6: // muxEnd
			return 6, status, out.Bytes(), ""
		case 7: // muxErr
			return 7, 0, nil, string(msg[5:])
		}
	}
}

// 12. POST /api/v1/attachments ReadOnly, DenyPaths, unknown/disabled ?node= fail-closed, and stripped query forwarding.
func TestTier5_AttachmentUploadReadOnlyDenyPathsAndExplicitNode(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-Att-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-att-sec",
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	openEnv := NewNodeEnv(t)
	secretDir := filepath.Join(openEnv.WorkspaceRoot, "secret")
	openDir := filepath.Join(openEnv.WorkspaceRoot, "open")
	_ = os.MkdirAll(secretDir, 0o755)
	_ = os.MkdirAll(openDir, 0o755)
	lsOpen := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: openEnv.WorkspaceRoot, NodeTag: "t5att-open"})
	lsOpen.AddCascade("cid-att-secret", "Secret Att", secretDir, nil)
	lsOpen.AddCascade("cid-att-open", "Open Att", openDir, nil)
	nodeOpen := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "T5-Att-Open",
		Env:       openEnv,
		MockLS:    lsOpen,
		DenyPaths: []string{secretDir},
	})

	roEnv := NewNodeEnv(t)
	lsRO := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "t5att-ro"})
	lsRO.AddCascade("cid-att-ro", "RO Att", roEnv.WorkspaceRoot, nil)
	nodeRO := StartLANNode(t, hubStack, NodeStackOptions{
		Name:     "T5-Att-RO",
		Env:      roEnv,
		MockLS:   lsRO,
		ReadOnly: true,
	})

	disEnv := NewNodeEnv(t)
	lsDis := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: disEnv.WorkspaceRoot, NodeTag: "t5att-dis"})
	nodeDis := StartLANNode(t, hubStack, NodeStackOptions{
		Name:   "T5-Att-Dis",
		Env:    disEnv,
		MockLS: lsDis,
	})
	disCfg, ok := hubStack.Hub.Store().GetNode(nodeDis.NodeID)
	if !ok {
		t.Fatalf("missing disabled node in store")
	}
	disCfg.Enabled = false
	if _, err := hubStack.Hub.Store().UpsertNode(disCfg); err != nil {
		t.Fatalf("disable node: %v", err)
	}

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-Att-Phone", "ios", false)

	upload := func(rawQuery, name string) (int, []byte) {
		p := "/api/v1/attachments"
		if rawQuery != "" {
			p += "?" + rawQuery
		}
		resp, body, err := client.Do(http.MethodPost, p, []byte("attachment-data"), map[string]string{
			"Content-Type": "text/plain",
			"X-File-Name":  url.PathEscape(name),
		})
		if err != nil {
			t.Fatalf("POST %s failed: %v", p, err)
		}
		return resp.StatusCode, body
	}

	// ReadOnly explicit ?node= and cascadeId -> 403
	if code, body := upload("node="+url.QueryEscape(nodeRO.NodeID), "ro1.txt"); code != http.StatusForbidden {
		t.Fatalf("expected 403 for ReadOnly ?node=, got %d (%s)", code, string(body))
	}
	if code, body := upload("cascadeId=cid-att-ro", "ro2.txt"); code != http.StatusForbidden {
		t.Fatalf("expected 403 for ReadOnly cascadeId, got %d (%s)", code, string(body))
	}
	if entries, _ := os.ReadDir(roEnv.InboxDir); len(entries) != 0 {
		t.Fatalf("expected 0 inbox files on ReadOnly node, got %d", len(entries))
	}

	// DenyPaths cascadeId (cold cache AND with explicit ?node=) -> 403
	if code, body := upload("cascadeId=cid-att-secret", "sec1.txt"); code != http.StatusForbidden {
		t.Fatalf("expected 403 for DenyPaths cascadeId, got %d (%s)", code, string(body))
	}
	if code, body := upload("node="+url.QueryEscape(nodeOpen.NodeID)+"&cascadeId=cid-att-secret", "sec2.txt"); code != http.StatusForbidden {
		t.Fatalf("expected 403 for explicit ?node=+DenyPaths cascadeId, got %d (%s)", code, string(body))
	}

	// Unknown ?node=, headless ?node=local, unknown cascadeId -> 404; disabled ?node= -> 403
	if code, body := upload("node=ghost-node", "ghost.txt"); code != http.StatusNotFound {
		t.Fatalf("expected 404 for ?node=ghost-node, got %d (%s)", code, string(body))
	}
	if code, body := upload("mgy_node=ghost-node", "ghost2.txt"); code != http.StatusNotFound {
		t.Fatalf("expected 404 for ?mgy_node=ghost-node, got %d (%s)", code, string(body))
	}
	if code, body := upload("node=local", "local.txt"); code != http.StatusNotFound {
		t.Fatalf("expected 404 for headless ?node=local, got %d (%s)", code, string(body))
	}
	if code, body := upload("cascadeId=cid-does-not-exist", "missing.txt"); code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown cascadeId, got %d (%s)", code, string(body))
	}
	if code, body := upload("node="+url.QueryEscape(nodeDis.NodeID), "dis.txt"); code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled ?node=, got %d (%s)", code, string(body))
	}
	if entries, _ := os.ReadDir(hubEnv.InboxDir); len(entries) != 0 {
		t.Fatalf("expected 0 fallback files in Hub local inbox on fail-closed errors, got %d", len(entries))
	}

	// Allowed open cascade / explicit writable node -> 200 and staged with valid attachment metadata
	code, body := upload("node="+url.QueryEscape(nodeOpen.NodeID)+"&cascadeId=cid-att-open", "open-att.txt")
	if code != http.StatusOK {
		t.Fatalf("expected 200 on writable nodeOpen with cid-att-open, got %d (%s)", code, string(body))
	}
	var att proxy.Attachment
	if err := json.Unmarshal(body, &att); err != nil || att.ID == "" || att.Name != "open-att.txt" {
		t.Fatalf("expected valid attachment response on nodeOpen, got err=%v att=%+v body=%s", err, att, string(body))
	}
	if code, body := upload("mgy_node="+url.QueryEscape(nodeOpen.NodeID), "open-att2.txt"); code != http.StatusOK {
		t.Fatalf("expected 200 on ?mgy_node= writable nodeOpen, got %d (%s)", code, string(body))
	}
}

// 13. GET /gateway/rpc-mux enforces ReadOnly, DenyPaths, cascade ownership, and explicit ?node= fail-closed.
func TestTier5_RPCMuxPolicyReadOnlyDenyPathsAndOwnership(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-Mux-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-mux-sec",
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	openEnv := NewNodeEnv(t)
	secretDir := filepath.Join(openEnv.WorkspaceRoot, "secret")
	openDir := filepath.Join(openEnv.WorkspaceRoot, "open")
	_ = os.MkdirAll(secretDir, 0o755)
	_ = os.MkdirAll(openDir, 0o755)
	lsOpen := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: openEnv.WorkspaceRoot, NodeTag: "t5mux-open"})
	lsOpen.AddCascade("cid-mux-secret", "Mux Secret", secretDir, nil)
	lsOpen.AddCascade("cid-mux-open", "Mux Open", openDir, nil)
	nodeOpen := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "T5-Mux-Open",
		Env:       openEnv,
		MockLS:    lsOpen,
		DenyPaths: []string{secretDir},
	})

	roEnv := NewNodeEnv(t)
	lsRO := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "t5mux-ro"})
	lsRO.AddCascade("cid-mux-ro", "Mux RO", roEnv.WorkspaceRoot, nil)
	nodeRO := StartLANNode(t, hubStack, NodeStackOptions{
		Name:     "T5-Mux-RO",
		Env:      roEnv,
		MockLS:   lsRO,
		ReadOnly: true,
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-Mux-Phone", "ios", false)
	t5WarmCascadeIndex(t, client)

	// Upgrade-level checks: unknown ?node= -> 404, denied ?cascadeId= -> 403
	if conn, resp, err := client.DialWS("/gateway/rpc-mux?node=ghost-node", nil, nil); err == nil {
		_ = conn.Close()
		t.Fatalf("expected DialWS ghost-node to fail")
	} else if resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on rpc-mux?node=ghost-node, got resp=%v err=%v", resp, err)
	}
	if conn, resp, err := client.DialWS("/gateway/rpc-mux?cascadeId=cid-mux-secret", nil, nil); err == nil {
		_ = conn.Close()
		t.Fatalf("expected DialWS denied cascadeId to fail")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on rpc-mux?cascadeId=cid-mux-secret, got resp=%v err=%v", resp, err)
	}

	// ReadOnly node: read RPC succeeds over mux, write RPCs return muxErr without hitting LS.
	roConn, _, err := client.DialWS("/gateway/rpc-mux?node="+url.QueryEscape(nodeRO.NodeID), nil, nil)
	if err != nil {
		t.Fatalf("DialWS nodeRO failed: %v", err)
	}
	defer roConn.Close()
	lsRO.ResetRequests()

	if err := roConn.WriteMessage(websocket.BinaryMessage, t5MuxOpenFrame(1, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", []byte(`{"cascadeId":"cid-mux-ro"}`))); err != nil {
		t.Fatalf("write read muxOpen: %v", err)
	}
	if typ, st, body, errTxt := t5ReadMuxFrame(t, roConn, 1); typ != 6 || st != http.StatusOK || !strings.Contains(string(body), "Mux RO") {
		t.Fatalf("expected read RPC on ReadOnly node to succeed via mux, got typ=%d st=%d err=%q body=%s", typ, st, errTxt, string(body))
	}

	if err := roConn.WriteMessage(websocket.BinaryMessage, t5MuxOpenFrame(2, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", []byte(`{"cascadeId":"cid-mux-ro","items":[{"text":"blocked"}]}`))); err != nil {
		t.Fatalf("write SendUserCascadeMessage muxOpen: %v", err)
	}
	if typ, _, _, errTxt := t5ReadMuxFrame(t, roConn, 2); typ != 7 || !strings.Contains(strings.ToLower(errTxt), "read-only") {
		t.Fatalf("expected muxErr read-only for SendUserCascadeMessage, got typ=%d err=%q", typ, errTxt)
	}
	if err := roConn.WriteMessage(websocket.BinaryMessage, t5MuxOpenFrame(3, "/api/exa.language_server_pb.LanguageServerService/StartCascade", []byte(`{}`))); err != nil {
		t.Fatalf("write StartCascade muxOpen: %v", err)
	}
	if typ, _, _, errTxt := t5ReadMuxFrame(t, roConn, 3); typ != 7 {
		t.Fatalf("expected muxErr for StartCascade on ReadOnly node, got typ=%d err=%q", typ, errTxt)
	}
	if len(lsRO.RequestsFor("SendUserCascadeMessage")) != 0 || len(lsRO.RequestsFor("StartCascade")) != 0 {
		t.Fatalf("expected 0 write RPCs forwarded to ReadOnly MockLS via rpc-mux")
	}

	// DenyPaths node: denied cascadeId (plain JSON & Connect-framed JSON), cross-node cascadeId, and binary proto blocked; open cascade allowed.
	openConn, _, err := client.DialWS("/gateway/rpc-mux?node="+url.QueryEscape(nodeOpen.NodeID), nil, nil)
	if err != nil {
		t.Fatalf("DialWS nodeOpen failed: %v", err)
	}
	defer openConn.Close()
	lsOpen.ResetRequests()

	if err := openConn.WriteMessage(websocket.BinaryMessage, t5MuxOpenFrame(10, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", []byte(`{"cascadeId":"cid-mux-secret"}`))); err != nil {
		t.Fatalf("write denied GetCascadeTrajectory: %v", err)
	}
	if typ, _, _, errTxt := t5ReadMuxFrame(t, openConn, 10); typ != 7 || !strings.Contains(strings.ToLower(errTxt), "denied") {
		t.Fatalf("expected muxErr denied for cid-mux-secret, got typ=%d err=%q", typ, errTxt)
	}

	// Connect 5-byte envelope wrapping JSON {"cascadeId":"cid-mux-secret"}
	innerJSON := []byte(`{"cascadeId":"cid-mux-secret"}`)
	connectEnv := make([]byte, 5+len(innerJSON))
	connectEnv[0] = 0
	binary.BigEndian.PutUint32(connectEnv[1:5], uint32(len(innerJSON)))
	copy(connectEnv[5:], innerJSON)
	if err := openConn.WriteMessage(websocket.BinaryMessage, t5MuxOpenFrame(11, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectorySteps", connectEnv)); err != nil {
		t.Fatalf("write Connect-framed denied muxOpen: %v", err)
	}
	if typ, _, _, errTxt := t5ReadMuxFrame(t, openConn, 11); typ != 7 {
		t.Fatalf("expected muxErr for Connect-framed cid-mux-secret, got typ=%d err=%q", typ, errTxt)
	}

	// Cross-node ownership violation: cid-mux-ro belongs to nodeRO, not nodeOpen
	if err := openConn.WriteMessage(websocket.BinaryMessage, t5MuxOpenFrame(12, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", []byte(`{"cascadeId":"cid-mux-ro"}`))); err != nil {
		t.Fatalf("write cross-node muxOpen: %v", err)
	}
	if typ, _, _, errTxt := t5ReadMuxFrame(t, openConn, 12); typ != 7 || !strings.Contains(errTxt, "belongs to node") {
		t.Fatalf("expected muxErr ownership mismatch for cid-mux-ro, got typ=%d err=%q", typ, errTxt)
	}

	// Binary non-JSON payload on DenyPaths node fails closed
	if err := openConn.WriteMessage(websocket.BinaryMessage, t5MuxOpenFrame(13, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", []byte{0x08, 0x01, 0x12, 0x04, 'a', 'b', 'c', 'd'})); err != nil {
		t.Fatalf("write binary muxOpen: %v", err)
	}
	if typ, _, _, errTxt := t5ReadMuxFrame(t, openConn, 13); typ != 7 {
		t.Fatalf("expected muxErr for non-JSON binary payload on DenyPaths node, got typ=%d err=%q", typ, errTxt)
	}

	// Multi-key smuggling: primary cascadeId is open, secondary key references denied/cross-node/missing cascade -> muxErr
	for _, tc := range []struct {
		id      uint32
		name    string
		payload string
		wantErr string
	}{
		{14, "secondary_denied_parentCascadeId", `{"cascadeId":"cid-mux-open","parentCascadeId":"cid-mux-secret"}`, "denied"},
		{15, "secondary_denied_sourceCascadeId", `{"cascadeId":"cid-mux-open","sourceCascadeId":"cid-mux-secret"}`, "denied"},
		{16, "secondary_crossnode_sourceCascadeId", `{"cascadeId":"cid-mux-open","sourceCascadeId":"cid-mux-ro"}`, "belongs to node"},
	} {
		if err := openConn.WriteMessage(websocket.BinaryMessage, t5MuxOpenFrame(tc.id, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", []byte(tc.payload))); err != nil {
			t.Fatalf("write %s muxOpen: %v", tc.name, err)
		}
		if typ, _, _, errTxt := t5ReadMuxFrame(t, openConn, tc.id); typ != 7 || !strings.Contains(strings.ToLower(errTxt), tc.wantErr) {
			t.Fatalf("expected muxErr (%s) for %s, got typ=%d err=%q", tc.wantErr, tc.name, typ, errTxt)
		}
	}

	if got := len(lsOpen.RequestsFor("GetCascadeTrajectory")) + len(lsOpen.RequestsFor("GetCascadeTrajectorySteps")); got != 0 {
		t.Fatalf("expected 0 blocked GetCascadeTrajectory* hits on lsOpen before ghost probe/open call, got %d", got)
	}

	// Missing secondary cascadeId triggers hidden-subagent probe (for cid-mux-ghost only) and fails closed with muxErr without running cid-mux-open
	if err := openConn.WriteMessage(websocket.BinaryMessage, t5MuxOpenFrame(17, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", []byte(`{"cascadeId":"cid-mux-open","parentConversationId":"cid-mux-ghost"}`))); err != nil {
		t.Fatalf("write secondary_missing_parentConversationId muxOpen: %v", err)
	}
	if typ, _, _, errTxt := t5ReadMuxFrame(t, openConn, 17); typ != 7 || !strings.Contains(strings.ToLower(errTxt), "cascade not found") {
		t.Fatalf("expected muxErr (cascade not found) for secondary_missing_parentConversationId, got typ=%d err=%q", typ, errTxt)
	}
	for _, req := range lsOpen.RequestsFor("GetCascadeTrajectory") {
		if strings.Contains(string(req.Body), "cid-mux-open") {
			t.Fatalf("blocked multi-key muxOpen leaked cid-mux-open to lsOpen: %s", string(req.Body))
		}
	}

	// Allowed open cascade (including matching secondary key) succeeds over the same mux WebSocket
	if err := openConn.WriteMessage(websocket.BinaryMessage, t5MuxOpenFrame(18, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", []byte(`{"cascadeId":"cid-mux-open","parentCascadeId":"cid-mux-open"}`))); err != nil {
		t.Fatalf("write open muxOpen: %v", err)
	}
	if typ, st, body, errTxt := t5ReadMuxFrame(t, openConn, 18); typ != 6 || st != http.StatusOK || !strings.Contains(string(body), "Mux Open") {
		t.Fatalf("expected 200 for open cascade over rpc-mux, got typ=%d st=%d err=%q body=%s", typ, st, errTxt, string(body))
	}
}

// 14. POST /gateway/subagent/message {"recipient":...} routes to owning node and enforces DenyPaths & ReadOnly.
func TestTier5_SubagentMessageRecipientRoutingAndPolicy(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-SubMsg-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-submsg-sec",
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	envA := NewNodeEnv(t)
	secretDir := filepath.Join(envA.WorkspaceRoot, "secret")
	openDir := filepath.Join(envA.WorkspaceRoot, "open")
	_ = os.MkdirAll(secretDir, 0o755)
	_ = os.MkdirAll(openDir, 0o755)
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envA.WorkspaceRoot, NodeTag: "t5sm-a"})
	lsA.SetHandler("SendAgentMessage", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	lsA.AddCascade("cid-sm-secret", "SM Secret Parent", secretDir, nil)
	lsA.AddCascade("cid-sm-open", "SM Open Parent", openDir, nil)
	lsA.AddHiddenSubagent("sub-sm-secret", "cid-sm-secret", "SM Secret Sub", secretDir)
	lsA.AddSubagent("sub-sm-open", "cid-sm-open", "SM Open Sub", openDir)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "T5-SM-A",
		Env:       envA,
		MockLS:    lsA,
		DenyPaths: []string{secretDir},
	})

	envRO := NewNodeEnv(t)
	lsRO := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envRO.WorkspaceRoot, NodeTag: "t5sm-ro"})
	lsRO.SetHandler("SendAgentMessage", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	lsRO.AddCascade("cid-sm-ro", "SM RO Parent", envRO.WorkspaceRoot, nil)
	lsRO.AddSubagent("sub-sm-ro", "cid-sm-ro", "SM RO Sub", envRO.WorkspaceRoot)
	_ = StartLANNode(t, hubStack, NodeStackOptions{
		Name:     "T5-SM-RO",
		Env:      envRO,
		MockLS:   lsRO,
		ReadOnly: true,
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-SM-Phone", "ios", false)

	// Cold cache: recipient=sub-sm-secret -> 403 DenyPaths, 0 SendAgentMessage calls
	lsA.ResetRequests()
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/subagent/message", map[string]any{
		"recipient": "sub-sm-secret",
		"content":   "hello secret",
	}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for recipient=sub-sm-secret, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Parameter smuggling: cascadeId=sub-sm-open + recipient=sub-sm-secret -> 403
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/subagent/message", map[string]any{
		"cascadeId": "sub-sm-open",
		"recipient": "sub-sm-secret",
		"content":   "smuggled",
	}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 when smuggled recipient=sub-sm-secret, got code=%d err=%v body=%s", code, err, string(body))
	}
	if len(lsA.RequestsFor("SendAgentMessage")) != 0 {
		t.Fatalf("expected 0 SendAgentMessage calls for denied subagents")
	}

	// ReadOnly node subagent -> 403
	lsRO.ResetRequests()
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/subagent/message", map[string]any{
		"recipient": "sub-sm-ro",
		"content":   "blocked ro",
	}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for ReadOnly subagent recipient, got code=%d err=%v body=%s", code, err, string(body))
	}
	if len(lsRO.RequestsFor("SendAgentMessage")) != 0 {
		t.Fatalf("expected 0 SendAgentMessage calls on ReadOnly LS")
	}

	// Open subagent -> 200 and routed to lsA
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/subagent/message", map[string]any{
		"recipient": "sub-sm-open",
		"content":   "proceed",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 for open subagent recipient, got code=%d err=%v body=%s", code, err, string(body))
	}
	if reqs := lsA.RequestsFor("SendAgentMessage"); len(reqs) != 1 || !strings.Contains(string(reqs[0].Body), "sub-sm-open") {
		t.Fatalf("expected SendAgentMessage routed to lsA for sub-sm-open, got %+v", reqs)
	}
}

// 15. POST /gateway/tasks/background/log with {"taskId":...} only enforces DenyPaths after GET /gateway/tasks/background (and cold ?node=).
func TestTier5_BackgroundTaskLogByTaskIdOnlyDenyPaths(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-TaskOnly-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-taskonly-sec",
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	nodeEnv := NewNodeEnv(t)
	secretDir := filepath.Join(nodeEnv.WorkspaceRoot, "secret")
	openDir := filepath.Join(nodeEnv.WorkspaceRoot, "open")
	secretLogDir := filepath.Join(secretDir, ".system_generated", "tasks")
	openLogDir := filepath.Join(openDir, ".system_generated", "tasks")
	_ = os.MkdirAll(secretLogDir, 0o755)
	_ = os.MkdirAll(openLogDir, 0o755)
	secretLogFile := filepath.Join(secretLogDir, "task-secret.log")
	openLogFile := filepath.Join(openLogDir, "task-open.log")
	_ = os.WriteFile(secretLogFile, []byte("SECRET_TASK_LOG_LINE\n"), 0o600)
	_ = os.WriteFile(openLogFile, []byte("OPEN_TASK_LOG_LINE\n"), 0o600)

	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeEnv.WorkspaceRoot, NodeTag: "t5to"})
	ls.AddCascade("cid-t5-to-secret", "Secret Task Parent", secretDir, nil)
	ls.AddCascade("cid-t5-to-open", "Open Task Parent", openDir, nil)
	ls.BackgroundTasks = []map[string]any{
		{
			"conversationId": "cid-t5-to-secret",
			"task": map[string]any{
				"taskId": "task-secret-only-1",
				"logUri": "file://" + filepath.ToSlash(secretLogFile),
			},
		},
		{
			"conversationId": "cid-t5-to-open",
			"task": map[string]any{
				"taskId": "task-open-only-1",
				"logUri": "file://" + filepath.ToSlash(openLogFile),
			},
		},
	}

	node := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "T5-TaskOnly-Tun",
		Env:       nodeEnv,
		MockLS:    ls,
		DenyPaths: []string{secretDir},
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-TaskOnly-Phone", "ios", false)

	// 1. Cold explicit ?node= with taskId only -> 403 DenyPaths
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/tasks/background/log?node="+url.QueryEscape(node.NodeID), map[string]any{
		"taskId": "task-secret-only-1",
	}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("cold explicit ?node= taskId-only expected 403, got code=%d err=%v body=%s", code, err, string(body))
	}
	if strings.Contains(string(body), "SECRET_TASK_LOG_LINE") {
		t.Fatalf("leaked secret log on cold ?node= request: %s", string(body))
	}

	// 2. Warm taskIndex via GET /gateway/tasks/background, then query {"taskId":"task-secret-only-1"} only -> 403
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/tasks/background", nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/tasks/background failed: code=%d err=%v body=%s", code, err, string(body))
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/tasks/background/log", map[string]any{
		"taskId": "task-secret-only-1",
	}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("warm taskId-only secret expected 403 DenyPaths, got code=%d err=%v body=%s", code, err, string(body))
	}
	if strings.Contains(string(body), "SECRET_TASK_LOG_LINE") {
		t.Fatalf("leaked secret log on warm taskId-only request: %s", string(body))
	}

	// 3. Open task with {"taskId":"task-open-only-1"} only -> 200
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/tasks/background/log", map[string]any{
		"taskId": "task-open-only-1",
	}, nil)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), "OPEN_TASK_LOG_LINE") {
		t.Fatalf("open taskId-only expected 200 with OPEN_TASK_LOG_LINE, got code=%d err=%v body=%s", code, err, string(body))
	}
}

// 16. POST /gateway/search/code & /gateway/search/files resolve cascadeId, fail closed on unknown cascadeId, and enforce DenyPaths even with decoy workspaceUri.
func TestTier5_WorkspaceSearchCascadeIdDenyPathsAndDecoyWorkspace(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-Search-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-search-sec",
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	envA := NewNodeEnv(t)
	secretDir := filepath.Join(envA.WorkspaceRoot, "secret")
	openDir := filepath.Join(envA.WorkspaceRoot, "open")
	_ = os.MkdirAll(secretDir, 0o755)
	_ = os.MkdirAll(openDir, 0o755)
	_ = os.WriteFile(filepath.Join(secretDir, "secret.go"), []byte("package s\nconst SecretTok = \"SECRET_SEARCH_TOKEN\"\n"), 0o600)
	_ = os.WriteFile(filepath.Join(openDir, "open.go"), []byte("package o\nconst OpenTok = \"OPEN_SEARCH_TOKEN\"\n"), 0o600)

	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envA.WorkspaceRoot, NodeTag: "t5search-a"})
	lsA.AddCascade("cid-search-secret", "Search Secret", secretDir, nil)
	lsA.AddCascade("cid-search-open", "Search Open", openDir, nil)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "T5-Search-A",
		Env:       envA,
		MockLS:    lsA,
		DenyPaths: []string{secretDir},
	})

	envB := NewNodeEnv(t)
	openDirB := filepath.Join(envB.WorkspaceRoot, "open-b")
	_ = os.MkdirAll(openDirB, 0o755)
	_ = os.WriteFile(filepath.Join(openDirB, "open_b.go"), []byte("package b\nconst OpenB = \"OPEN_B_TOKEN\"\n"), 0o600)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot, NodeTag: "t5search-b"})
	lsB.AddCascade("cid-search-b", "Search B", openDirB, nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{
		Name:   "T5-Search-B",
		Env:    envB,
		MockLS: lsB,
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-Search-Phone", "ios", false)

	for _, phase := range []string{"cold", "warm"} {
		if phase == "warm" {
			t5WarmCascadeIndex(t, client)
		}
		lsA.ResetRequests()
		lsB.ResetRequests()

		// cascadeId-only & decoy workspaceUri on same node or nodeB must fail with 403 DenyPaths
		for _, tc := range []struct {
			name string
			path string
			body map[string]any
		}{
			{"code_cid_only", "/gateway/search/code", map[string]any{"cascadeId": "cid-search-secret", "query": "SECRET_SEARCH_TOKEN"}},
			{"files_cid_only", "/gateway/search/files", map[string]any{"cascadeId": "cid-search-secret", "query": "secret"}},
			{"code_decoy_same_node", "/gateway/search/code", map[string]any{"cascadeId": "cid-search-secret", "workspaceUri": "file://" + filepath.ToSlash(openDir), "query": "SECRET_SEARCH_TOKEN"}},
			{"files_decoy_other_node", "/gateway/search/files", map[string]any{"cascadeId": "cid-search-secret", "workspaceUri": "file://" + filepath.ToSlash(openDirB), "query": "open_b"}},
		} {
			code, body, err := client.DoJSON(http.MethodPost, tc.path, tc.body, nil)
			if err != nil || code != http.StatusForbidden {
				t.Fatalf("[%s] %s expected 403 DenyPaths, got code=%d err=%v body=%s", phase, tc.name, code, err, string(body))
			}
			if strings.Contains(string(body), "SECRET_SEARCH_TOKEN") {
				t.Fatalf("[%s] %s leaked secret token: %s", phase, tc.name, string(body))
			}
		}
		if len(lsA.RequestsFor("SearchCode")) != 0 || len(lsA.RequestsFor("SearchFiles")) != 0 ||
			len(lsB.RequestsFor("SearchCode")) != 0 || len(lsB.RequestsFor("SearchFiles")) != 0 {
			t.Fatalf("[%s] expected 0 SearchCode/SearchFiles LS hits for denied cascadeId", phase)
		}
	}

	// Unknown cascadeId fails closed (404)
	for _, ep := range []string{"/gateway/search/code", "/gateway/search/files"} {
		code, body, err := client.DoJSON(http.MethodPost, ep, map[string]any{"cascadeId": "cid-search-missing", "query": "x"}, nil)
		if err != nil || code != http.StatusNotFound {
			t.Fatalf("%s unknown cascadeId expected 404, got code=%d err=%v body=%s", ep, code, err, string(body))
		}
	}

	// Open cascade search succeeds (200)
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/search/code", map[string]any{"cascadeId": "cid-search-open", "query": "OPEN_SEARCH_TOKEN"}, nil)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), "open.go") {
		t.Fatalf("open /gateway/search/code expected 200 with open.go, got code=%d err=%v body=%s", code, err, string(body))
	}
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/search/files", map[string]any{"cascadeId": "cid-search-open", "query": "open"}, nil)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), "open.go") {
		t.Fatalf("open /gateway/search/files expected 200 with open.go, got code=%d err=%v body=%s", code, err, string(body))
	}
}

// 17. POST /gateway/tasks/background/log enforces DenyPaths on taskId's real conversationId & logUri even when caller supplies decoy conversationId/logUri.
func TestTier5_BackgroundTaskLogDecoyConversationAndLogURIDenyPaths(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "T5-TaskDecoy-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "t5-taskdecoy-sec",
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	envA := NewNodeEnv(t)
	secretDir := filepath.Join(envA.WorkspaceRoot, "secret")
	openDir := filepath.Join(envA.WorkspaceRoot, "open")
	openLogDir := filepath.Join(openDir, ".system_generated", "tasks")
	_ = os.MkdirAll(secretDir, 0o755)
	_ = os.MkdirAll(openLogDir, 0o755)
	// Put the secret task's logUri outside DenyPaths (under openLogDir) while its conversationId lives in secretDir!
	secretTaskExternalLog := filepath.Join(openLogDir, "task-secret-ext.log")
	openTaskLog := filepath.Join(openLogDir, "task-open-ext.log")
	_ = os.WriteFile(secretTaskExternalLog, []byte("SECRET_CONVERSATION_LOG_LINE\n"), 0o600)
	_ = os.WriteFile(openTaskLog, []byte("OPEN_CONVERSATION_LOG_LINE\n"), 0o600)

	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envA.WorkspaceRoot, NodeTag: "t5td-a"})
	lsA.AddCascade("cid-td-secret", "TD Secret", secretDir, nil)
	lsA.AddCascade("cid-td-open", "TD Open", openDir, nil)
	lsA.BackgroundTasks = []map[string]any{
		{
			"conversationId": "cid-td-secret",
			"task": map[string]any{
				"taskId": "task-td-secret",
				"logUri": "file://" + filepath.ToSlash(secretTaskExternalLog),
			},
		},
		{
			"conversationId": "cid-td-open",
			"task": map[string]any{
				"taskId": "task-td-open",
				"logUri": "file://" + filepath.ToSlash(openTaskLog),
			},
		},
	}
	nodeA := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "T5-TD-A",
		Env:       envA,
		MockLS:    lsA,
		DenyPaths: []string{secretDir},
	})

	envB := NewNodeEnv(t)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: envB.WorkspaceRoot, NodeTag: "t5td-b"})
	lsB.AddCascade("cid-td-b-open", "TD B Open", envB.WorkspaceRoot, nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{
		Name:   "T5-TD-B",
		Env:    envB,
		MockLS: lsB,
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "T5-TD-Phone", "ios", false)

	// 1. Cold ?node=nodeA with real taskId + decoy open conversationId + decoy open logUri -> 403
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/tasks/background/log?node="+url.QueryEscape(nodeA.NodeID), map[string]any{
		"taskId":         "task-td-secret",
		"conversationId": "cid-td-open",
		"logUri":         "file://" + filepath.ToSlash(openTaskLog),
	}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("cold ?node= decoy task log expected 403, got code=%d err=%v body=%s", code, err, string(body))
	}
	if strings.Contains(string(body), "SECRET_CONVERSATION_LOG_LINE") {
		t.Fatalf("leaked secret log on cold ?node= decoy request: %s", string(body))
	}

	// 2. Warm taskMeta via GET /gateway/tasks/background, then test same-node & cross-node decoy conversationId -> 403
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/tasks/background", nil, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/tasks/background failed: code=%d err=%v body=%s", code, err, string(body))
	}
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"same_node_decoy_cid_and_logUri", map[string]any{
			"taskId":         "task-td-secret",
			"conversationId": "cid-td-open",
			"logUri":         "file://" + filepath.ToSlash(openTaskLog),
		}},
		{"cross_node_decoy_cid", map[string]any{
			"taskId":         "task-td-secret",
			"conversationId": "cid-td-b-open",
		}},
	} {
		code, body, err = client.DoJSON(http.MethodPost, "/gateway/tasks/background/log", tc.body, nil)
		if err != nil || code != http.StatusForbidden {
			t.Fatalf("warm %s expected 403 DenyPaths, got code=%d err=%v body=%s", tc.name, code, err, string(body))
		}
		if strings.Contains(string(body), "SECRET_CONVERSATION_LOG_LINE") {
			t.Fatalf("warm %s leaked secret log: %s", tc.name, string(body))
		}
	}

	// 3. Positive control: open task succeeds (200)
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/tasks/background/log", map[string]any{
		"taskId":         "task-td-open",
		"conversationId": "cid-td-open",
	}, nil)
	if err != nil || code != http.StatusOK || !strings.Contains(string(body), "OPEN_CONVERSATION_LOG_LINE") {
		t.Fatalf("open task expected 200 with OPEN_CONVERSATION_LOG_LINE, got code=%d err=%v body=%s", code, err, string(body))
	}
}
