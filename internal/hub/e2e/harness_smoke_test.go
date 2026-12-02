package e2e_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"antigravity-mobile/internal/auth"
	"antigravity-mobile/internal/config"
	"antigravity-mobile/internal/hub"
	"antigravity-mobile/internal/proxy"

	"github.com/gorilla/websocket"
)

func TestHarnessIsolationAndAuthSmoke(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:    env,
		Name:   "Smoke-Hub",
		MockLS: ls,
	})

	if got := config.GetDataDir(); got != env.DataDir {
		t.Fatalf("config.GetDataDir() = %q, want %q", got, env.DataDir)
	}
	if got := auth.DefaultDataDir(); got != env.DataDir {
		t.Fatalf("auth.DefaultDataDir() = %q, want %q", got, env.DataDir)
	}
	inbox, err := proxy.AttachmentInboxDir()
	if err != nil {
		t.Fatalf("AttachmentInboxDir: %v", err)
	}
	if inbox != env.InboxDir {
		t.Fatalf("AttachmentInboxDir() = %q, want %q", inbox, env.InboxDir)
	}
	for _, p := range []string{env.Home, env.DataDir, env.InboxDir, env.WorkspaceRoot} {
		if strings.Contains(strings.ToLower(p), "/scratch/") {
			t.Fatalf("isolated path contains /scratch/: %q", p)
		}
	}

	c := hubStack.NewClient()

	var hz map[string]any
	status, body, err := c.DoJSON(http.MethodGet, "/healthz", nil, &hz)
	if err != nil || status != http.StatusOK || hz["status"] != "ok" || hz["e2ee"] != true {
		t.Fatalf("/healthz unexpected: status=%d err=%v body=%s", status, err, string(body))
	}

	var rz map[string]any
	status, body, err = c.DoJSON(http.MethodGet, "/readyz", nil, &rz)
	if err != nil || status != http.StatusOK || rz["status"] != "ready" {
		t.Fatalf("/readyz unexpected: status=%d err=%v body=%s", status, err, string(body))
	}

	// Proxied unauthenticated call must be rejected (401).
	proxied := c.Clone()
	proxied.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.5"
	status, _, err = proxied.DoJSON(http.MethodGet, "/gateway/status", nil, nil)
	if err != nil || status != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated proxied /gateway/status, got status=%d err=%v", status, err)
	}

	// Pair via admin session + code, then verify authenticated /gateway/status.
	pr := c.PairViaSessionAndCode(t, env.AdminToken, "iPhone-Smoke", "ios", true)
	if pr.DeviceID == "" || pr.DeviceToken == "" || len(c.E2EEKey) == 0 {
		t.Fatalf("expected valid pairing + E2EE key, got %+v", pr)
	}

	var gwStatus proxy.GatewayStatus
	status, body, err = c.DoJSON(http.MethodGet, "/gateway/status", nil, &gwStatus)
	if err != nil || status != http.StatusOK || gwStatus.Status != "connected" {
		t.Fatalf("authenticated /gateway/status failed: status=%d err=%v body=%s", status, err, string(body))
	}

	// Verify MockLanguageServer.Models (displayName + recommended) feeds /gateway/models cleanly.
	var modelsResp struct {
		Models []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Enum string `json:"enum"`
		} `json:"models"`
	}
	status, body, err = c.DoJSON(http.MethodGet, "/gateway/models", nil, &modelsResp)
	if err != nil || status != http.StatusOK || len(modelsResp.Models) == 0 {
		t.Fatalf("/gateway/models failed: status=%d err=%v body=%s", status, err, string(body))
	}
	var foundModel bool
	for _, m := range modelsResp.Models {
		if m.Enum == "MODEL_PLACEHOLDER_M318" && strings.Contains(m.Name, "Gemini 3.8 Flash") {
			foundModel = true
		}
	}
	if !foundModel {
		t.Fatalf("expected MODEL_PLACEHOLDER_M318 (Gemini 3.8 Flash) in /gateway/models, got %s", string(body))
	}
}

func TestHarnessHubLANAndTunnelSmoke(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "TLS-Headless-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		HubSecret:     "smoke-cluster-secret",
		ProbeTimeout:  600 * time.Millisecond,
		ListTimeout:   1200 * time.Millisecond,
	})

	lanLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "lan"})
	lanLS.AddCascade("cid-lan-1", "LAN Session", "", nil)
	lanLS.AddSubagent("sub-lan-1", "cid-lan-1", "LAN Subagent", "")
	tunLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "tun"})
	tunLS.AddCascade("cid-tun-1", "Tunnel Session", "", nil)

	lanNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "LAN-Mac", MockLS: lanLS})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tunnel-Linux", MockLS: tunLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "TestPhone", "ios", false)

	var hubStatus hub.HubStatusResponse
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/hub/status?probe=1", nil, &hubStatus)
	if err != nil || code != http.StatusOK {
		t.Fatalf("/gateway/hub/status failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if hubStatus.OnlineNodeCount < 2 {
		t.Fatalf("expected >=2 online nodes, got %d (%+v)", hubStatus.OnlineNodeCount, hubStatus.Nodes)
	}
	var sawTunnel bool
	for _, n := range hubStatus.Nodes {
		if n.ID == tunNode.NodeID && n.Online && n.Transport == hub.TransportTunnel && n.TunnelConnected {
			sawTunnel = true
		}
	}
	if !sawTunnel {
		t.Fatalf("expected tunnel node %s Online with TransportTunnel && TunnelConnected; nodes=%+v", tunNode.NodeID, hubStatus.Nodes)
	}

	// Aggregate GetAllCascadeTrajectories across LAN + Tunnel nodes.
	var trajResp struct {
		TrajectorySummaries map[string]map[string]any `json:"trajectorySummaries"`
	}
	code, body, err = client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories",
		map[string]any{},
		&trajResp,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GetAllCascadeTrajectories failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if _, ok := trajResp.TrajectorySummaries["cid-lan-1"]; !ok {
		t.Fatalf("missing cid-lan-1 in aggregated trajectories: %v", trajResp.TrajectorySummaries)
	}
	if _, ok := trajResp.TrajectorySummaries["cid-tun-1"]; !ok {
		t.Fatalf("missing cid-tun-1 in aggregated trajectories: %v", trajResp.TrajectorySummaries)
	}

	// Route SendUserCascadeMessage to each node individually.
	lanNode.MockLS.ResetRequests()
	tunNode.MockLS.ResetRequests()

	code, body, err = client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "cid-lan-1", "items": []map[string]any{{"text": "hi lan"}}},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage(cid-lan-1) failed: code=%d err=%v body=%s", code, err, string(body))
	}
	code, body, err = client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "cid-tun-1", "items": []map[string]any{{"text": "hi tun"}}},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("SendUserCascadeMessage(cid-tun-1) failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if got := len(lanNode.MockLS.RequestsFor("SendUserCascadeMessage")); got != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage on LAN LS, got %d", got)
	}
	if got := len(tunNode.MockLS.RequestsFor("SendUserCascadeMessage")); got != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage on Tunnel LS, got %d", got)
	}

	// Verify AddSubagent + POST /gateway/subagent/stop returns 200 and stops the subagent.
	var stopResp struct {
		Success bool     `json:"success"`
		Stopped []string `json:"stopped"`
	}
	code, body, err = client.DoJSON(
		http.MethodPost,
		"/gateway/subagent/stop",
		map[string]any{"conversationId": "sub-lan-1"},
		&stopResp,
	)
	if err != nil || code != http.StatusOK || !stopResp.Success || len(stopResp.Stopped) == 0 || stopResp.Stopped[0] != "sub-lan-1" {
		t.Fatalf("POST /gateway/subagent/stop failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// WebSocket echo + Sec-WebSocket-Protocol + Accept-Language over tunnel.
	tunNode.MockLS.ResetRequests()
	wsClient := client.Clone()
	wsClient.AcceptLanguage = "ja-JP"
	wsConn, wsResp, err := wsClient.DialWS("/voice/ws?node="+tunNode.NodeID, []string{"jetski-voice-proto"}, nil)
	if err != nil {
		t.Fatalf("DialWS /voice/ws over tunnel failed: err=%v resp=%v", err, wsResp)
	}
	if gotProto := wsConn.Subprotocol(); gotProto != "jetski-voice-proto" {
		_ = wsConn.Close()
		t.Fatalf("expected subprotocol jetski-voice-proto, got %q", gotProto)
	}
	if err := wsConn.WriteMessage(websocket.BinaryMessage, []byte("ping-tunnel")); err != nil {
		_ = wsConn.Close()
		t.Fatalf("WS WriteMessage: %v", err)
	}
	mt, msg, err := wsConn.ReadMessage()
	_ = wsConn.Close()
	if err != nil || mt != websocket.BinaryMessage || string(msg) != "ping-tunnel" {
		t.Fatalf("WS echo mismatch: mt=%d msg=%q err=%v", mt, string(msg), err)
	}

	// Artificial >1.7s delay cancels cleanly on caller context timeout without blocking.
	tunNode.MockLS.SetDelay("GetModelResponse", 2500*time.Millisecond)
	defer tunNode.MockLS.SetDelay("GetModelResponse", 0)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, tunNode.MockLS.Server.URL+"/exa.language_server_pb.LanguageServerService/GetModelResponse", strings.NewReader("{}"))
	req.Header.Set("x-codeium-csrf-token", tunNode.MockLS.CSRFToken)
	httpClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	defer httpClient.CloseIdleConnections()
	_, callErr := httpClient.Do(req)
	if callErr == nil {
		t.Fatalf("expected delayed call to abort on 150ms context timeout")
	}
}

func TestHarnessPersistenceAndPolicySmoke(t *testing.T) {
	hubEnv2 := NewIsolatedEnv(t)
	hubStack2 := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv2,
		Name:         "Policy-Hub",
		Headless:     true,
		ForceE2EE:    true,
		StrictReplay: true,
		HubSecret:    "policy-secret",
		ProbeTimeout: 400 * time.Millisecond,
		ListTimeout:  800 * time.Millisecond,
	})

	node2Env := NewNodeEnv(t)
	node2LS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: node2Env.WorkspaceRoot, NodeTag: "alpha"})
	node2LS.AddCascade("cid-persist-1", "Persisted Session", "", nil)
	node2 := StartLANNode(t, hubStack2, NodeStackOptions{Name: "Node-Alpha", Env: node2Env, MockLS: node2LS})

	// Local loopback client creates pairing session, then relay client pairs over /api/v1/e2ee/pair.
	localAdmin := hubStack2.NewClient()
	var sessResp struct {
		Code string `json:"code"`
	}
	code, body, err := localAdmin.DoJSON(http.MethodPost, "/api/v1/auth/session", nil, &sessResp, map[string]string{
		"Authorization": "Bearer " + hubEnv2.AdminToken,
	})
	if err != nil || code != http.StatusOK {
		t.Fatalf("create session failed: code=%d err=%v body=%s", code, err, string(body))
	}

	relayClient := hubStack2.NewClient()
	relayClient.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.10"
	// Plaintext API over relay must be blocked with 426 Upgrade Required.
	code, _, err = relayClient.DoJSON(http.MethodGet, "/gateway/status", nil, nil)
	if err != nil || code != http.StatusUpgradeRequired {
		t.Fatalf("expected 426 on plaintext relay /gateway/status, got code=%d err=%v", code, err)
	}

	if _, err := relayClient.PairEncrypted(sessResp.Code, "RelayPhone", "ios", ""); err != nil {
		t.Fatalf("PairEncrypted: %v", err)
	}

	// E2EE RPC (bin2 + flate): warm cascadeIndex and trajCache via GetAllCascadeTrajectories.
	status, _, respBody, err := relayClient.DoE2EE(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories",
		map[string]string{"Content-Type": "application/json"},
		[]byte(`{}`),
		true,
		true,
	)
	if err != nil || status != http.StatusOK || !strings.Contains(string(respBody), "cid-persist-1") {
		t.Fatalf("E2EE GetAllCascadeTrajectories failed: status=%d err=%v body=%s", status, err, string(respBody))
	}

	// E2EE WebSocket (/gateway/events) with seq=v1 and enc=flate.
	wsConn, _, err := relayClient.DialE2EEWS("/gateway/events", nil, true, true)
	if err != nil {
		t.Fatalf("DialE2EEWS: %v", err)
	}
	mt, frame, err := wsConn.ReadMessage()
	_ = wsConn.Close()
	if err != nil || mt != websocket.TextMessage || !strings.Contains(string(frame), "hello") {
		t.Fatalf("expected hello frame over E2EE WS, got mt=%d frame=%q err=%v", mt, string(frame), err)
	}

	// Test ReadOnly & DenyPaths policy enforcement and toggling ReadOnly off.
	SetNodePolicy(t, hubStack2, node2.NodeID, true, []string{filepath.Join(node2.MockLS.WorkspaceDir, "secret")})
	status, _, respBody, err = relayClient.DoE2EE(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]string{"Content-Type": "application/json"},
		[]byte(`{"cascadeId":"cid-persist-1","items":[{"text":"blocked"}]}`),
		true,
		false,
	)
	if err != nil || status != http.StatusForbidden {
		t.Fatalf("expected 403 on ReadOnly node write, got status=%d err=%v body=%s", status, err, string(respBody))
	}

	// Clear ReadOnly back to false, verify DenyPaths still blocks denied workspace path, while non-denied write passes.
	SetNodePolicy(t, hubStack2, node2.NodeID, false, []string{filepath.Join(node2.MockLS.WorkspaceDir, "secret")})
	status, _, respBody, err = relayClient.DoE2EE(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]string{"Content-Type": "application/json"},
		[]byte(`{"cascadeId":"cid-persist-1","items":[{"text":"allowed"}]}`),
		true,
		false,
	)
	if err != nil || status != http.StatusOK {
		t.Fatalf("expected 200 after clearing ReadOnly, got status=%d err=%v body=%s", status, err, string(respBody))
	}
	deniedPath := filepath.Join(node2.MockLS.WorkspaceDir, "secret", "key.txt")
	status, _, _, err = relayClient.DoE2EE(
		http.MethodGet,
		"/gateway/fs/dirs?node="+url.QueryEscape(node2.NodeID)+"&path="+url.QueryEscape(deniedPath),
		nil,
		nil,
		false,
		false,
	)
	if err != nil || status != http.StatusForbidden {
		t.Fatalf("expected 403 on DenyPaths read, got status=%d err=%v", status, err)
	}

	// Stop node2 while Hub is still running -> verify offline snapshot ([Node-Alpha·离线] + hubOffline: true).
	node2.Stack.Stop()
	status, _, respBody, err = relayClient.DoE2EE(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories",
		map[string]string{"Content-Type": "application/json"},
		[]byte(`{}`),
		true,
		false,
	)
	if err != nil || status != http.StatusOK {
		t.Fatalf("offline snapshot GetAllCascadeTrajectories failed: status=%d err=%v body=%s", status, err, string(respBody))
	}
	if !strings.Contains(string(respBody), "Node-Alpha·离线") || !strings.Contains(string(respBody), `"hubOffline":true`) {
		t.Fatalf("expected offline snapshot marker [Node-Alpha·离线] and hubOffline:true, got %s", string(respBody))
	}

	// Restart Hub on the same DataDir -> Stop() flushes hub_routes.json and reloaded Hub preserves it.
	restarted := RestartHubStack(t, hubStack2, GatewayStackOptions{
		Headless:     true,
		ForceE2EE:    true,
		StrictReplay: true,
		ProbeTimeout: 300 * time.Millisecond,
		ListTimeout:  500 * time.Millisecond,
	})
	if _, err := os.Stat(filepath.Join(hubEnv2.DataDir, "hub_routes.json")); err != nil {
		t.Fatalf("expected hub_routes.json persisted after RestartHubStack: %v", err)
	}
	rawRoutes, err := os.ReadFile(filepath.Join(hubEnv2.DataDir, "hub_routes.json"))
	if err != nil {
		t.Fatalf("read hub_routes.json: %v", err)
	}
	var persisted struct {
		Cascades map[string]string `json:"cascades"`
	}
	if err := json.Unmarshal(rawRoutes, &persisted); err != nil || persisted.Cascades["cid-persist-1"] != node2.NodeID {
		t.Fatalf("expected cid-persist-1 -> %s in hub_routes.json, got %s", node2.NodeID, string(rawRoutes))
	}
	// Verify restarted Hub loaded the node from hub_nodes.json.
	if st := restarted.Hub.BuildStatusResponse(false); st.TotalNodeCount < 1 {
		t.Fatalf("expected restarted Hub to reload persisted node from hub_nodes.json, got %+v", st)
	}
}

func TestHarnessRemediationSmoke(t *testing.T) {
	t.Run("PushRedactKeepLabelEnvPreserved", func(t *testing.T) {
		apns := NewMockAPNsServer(t)
		t.Setenv("MGY_PUSH_REDACT", "1")
		t.Setenv("MGY_PUSH_REDACT_KEEP_LABEL", "1")

		env := NewIsolatedEnv(t)
		ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot})
		hubStack := StartHubStack(t, GatewayStackOptions{
			Env:          env,
			Name:         "EnvRedact-Hub",
			MockLS:       ls,
			APNsRelayURL: apns.Server.URL,
		})

		c := hubStack.NewClient()
		pr := c.PairViaSessionAndCode(t, env.AdminToken, "iPhone-Redact", "ios", false)
		showLabel := true
		code, body, err := c.DoJSON(http.MethodPost, "/api/v1/device/push-token", map[string]any{
			"platform":              "ios",
			"token_type":            "alert",
			"token":                 strings.Repeat("cd", 32),
			"device_id":             pr.DeviceID,
			"notifications_enabled": true,
			"show_gateway_label":    showLabel,
			"gateway_label":         "EnvRedact-Hub",
		}, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("register push token failed: code=%d err=%v body=%s", code, err, string(body))
		}

		if err := hubStack.Notifier.NotifyCompleted("cid-secret", "Confidential Project Title", 3); err != nil {
			t.Fatalf("NotifyCompleted: %v", err)
		}
		alerts := apns.Alerts()
		if len(alerts) == 0 {
			t.Fatalf("expected APNs alert captured when MGY_PUSH_REDACT=1 & MGY_PUSH_REDACT_KEEP_LABEL=1")
		}
		got := alerts[0]
		if got.Subtitle != "EnvRedact-Hub" {
			t.Fatalf("expected gateway subtitle preserved via env var, got %q", got.Subtitle)
		}
		if strings.Contains(got.Title, "Confidential") || strings.Contains(got.Body, "Confidential") {
			t.Fatalf("expected redacted alert body/title, got title=%q body=%q", got.Title, got.Body)
		}
	})

	t.Run("StartCascadeForkFromAndSimulateRelayPair", func(t *testing.T) {
		env := NewIsolatedEnv(t)
		ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot})
		hubStack := StartHubStack(t, GatewayStackOptions{
			Env:           env,
			Name:          "RelayPair-Hub",
			MockLS:        ls,
			ForceE2EE:     true,
			SimulateRelay: true,
		})

		pairCode, err := hubStack.IssuePairingCode()
		if err != nil || pairCode == "" {
			t.Fatalf("IssuePairingCode failed: code=%q err=%v", pairCode, err)
		}
		rc := hubStack.NewClient()
		if _, err := rc.PairEncrypted(pairCode, "RelaySmokePhone", "ios", ""); err != nil {
			t.Fatalf("PairEncrypted with IssuePairingCode failed: %v", err)
		}

		customWS := "file://" + filepath.ToSlash(filepath.Join(env.WorkspaceRoot, "custom-ws"))
		startReq, _ := json.Marshal(map[string]any{
			"trajectoryType": "CORTEX_TRAJECTORY_TYPE_SIDE_QUESTION",
			"workspaceUris":  []string{customWS},
			"baseTrajectoryIdentifier": map[string]any{
				"forkFrom": map[string]any{
					"cascadeId":     "parent-fork-1",
					"stepIndex":     0,
					"referenceType": "CORTEX_TRAJECTORY_REFERENCE_TYPE_FORK",
				},
			},
		})
		status, _, respBody, err := rc.DoE2EE(
			http.MethodPost,
			"/api/exa.language_server_pb.LanguageServerService/StartCascade",
			map[string]string{"Content-Type": "application/json"},
			startReq,
			true,
			false,
		)
		if err != nil || status != http.StatusOK {
			t.Fatalf("StartCascade failed: status=%d err=%v body=%s", status, err, string(respBody))
		}
		var startOut struct {
			CascadeID string `json:"cascadeId"`
		}
		if err := json.Unmarshal(respBody, &startOut); err != nil || startOut.CascadeID == "" {
			t.Fatalf("unexpected StartCascade response: %s (%v)", string(respBody), err)
		}

		lsClient := NewClient(ls.Server.URL, true)
		defer lsClient.HTTPClient.CloseIdleConnections()
		status, trajBody, err := lsClient.DoJSON(
			http.MethodPost,
			"/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories",
			map[string]any{},
			nil,
			map[string]string{"x-codeium-csrf-token": ls.CSRFToken},
		)
		if err != nil || status != http.StatusOK {
			t.Fatalf("MockLS GetAllCascadeTrajectories failed: status=%d err=%v body=%s", status, err, string(trajBody))
		}
		var trajOut struct {
			TrajectorySummaries map[string]struct {
				TrajectoryMetadata struct {
					ParentConversationID string   `json:"parentConversationId"`
					WorkspaceURIs        []string `json:"workspaceUris"`
				} `json:"trajectoryMetadata"`
			} `json:"trajectorySummaries"`
		}
		if err := json.Unmarshal(trajBody, &trajOut); err != nil {
			t.Fatalf("decode GetAllCascadeTrajectories: %v", err)
		}
		got := trajOut.TrajectorySummaries[startOut.CascadeID]
		if got.TrajectoryMetadata.ParentConversationID != "parent-fork-1" {
			t.Fatalf("expected parentConversationId=parent-fork-1 via forkFrom, got %+v", got)
		}
		if len(got.TrajectoryMetadata.WorkspaceURIs) != 1 || got.TrajectoryMetadata.WorkspaceURIs[0] != customWS {
			t.Fatalf("expected workspaceUris=[%s], got %+v", customWS, got.TrajectoryMetadata.WorkspaceURIs)
		}
	})

	t.Run("ActiveHTTP2ShutdownNoDeadlock", func(t *testing.T) {
		env := NewIsolatedEnv(t)
		ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot})
		st := StartHubStack(t, GatewayStackOptions{
			Env:    env,
			Name:   "Shutdown-Hub",
			MockLS: ls,
			UseTLS: true,
		})

		ls.SetDelay("GetModelResponse", 3*time.Second)

		tr := &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			ForceAttemptHTTP2: true,
		}
		defer tr.CloseIdleConnections()
		h2c := &http.Client{Transport: tr}

		// Open active HTTP/2 StreamAgentStateUpdates and JetboxSubscribeToSummaries streams
		// directly on MockLanguageServer, plus an active delayed RPC and an open Gateway WS.
		ready1 := make(chan struct{})
		ready2 := make(chan struct{})
		var wg sync.WaitGroup

		openStream := func(method, payload string, ready chan struct{}) {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, ls.Server.URL+"/exa.language_server_pb.LanguageServerService/"+method, strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-codeium-csrf-token", ls.CSRFToken)
			resp, err := h2c.Do(req)
			if err != nil {
				close(ready)
				return
			}
			defer resp.Body.Close()
			buf := make([]byte, 64)
			_, _ = resp.Body.Read(buf)
			close(ready)
			_, _ = io.Copy(io.Discard, resp.Body)
		}

		wg.Add(2)
		go openStream("StreamAgentStateUpdates", `{"conversationId":"cid-active-1"}`, ready1)
		go openStream("JetboxSubscribeToSummaries", `{}`, ready2)
		<-ready1
		<-ready2

		delayStarted := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, ls.Server.URL+"/exa.language_server_pb.LanguageServerService/GetModelResponse", strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-codeium-csrf-token", ls.CSRFToken)
			close(delayStarted)
			if resp, err := h2c.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}()
		<-delayStarted
		time.Sleep(50 * time.Millisecond)

		c := st.NewClient()
		c.PairViaSessionAndCode(t, env.AdminToken, "WS-Client", "ios", false)
		wsConn, _, err := c.DialWS("/gateway/events", nil, nil)
		if err != nil {
			t.Fatalf("DialWS /gateway/events: %v", err)
		}
		defer wsConn.Close()

		start := time.Now()
		st.Stop()
		ls.Close()
		elapsed := time.Since(start)
		if elapsed >= 2*time.Second {
			t.Fatalf("expected immediate shutdown of active HTTP/2 streams & WS (<2s), took %v", elapsed)
		}
		wg.Wait()
	})
}
