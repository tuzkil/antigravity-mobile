package e2e_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"antigravity-mobile/internal/hub"
	"antigravity-mobile/internal/proxy"
)

// =========================================================================
// Feature F10 (Tier 2): v1.3.0+ Boundary, Policy & Security Tests
// =========================================================================

func TestTier2_F10_HotPairSecurityAndRetryExhaustion(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:            hubEnv,
		Name:           "HotPairSec-Hub",
		Headless:       true,
		UseTLS:         true,
		TunnelEnabled:  true,
		ListenLoopback: true,
		ProbeTimeout:   500 * time.Millisecond,
		ListTimeout:    1000 * time.Millisecond,
	})

	var mu sync.Mutex
	var capturedCode string
	stdEnv := NewNodeEnv(t)
	std := StartStandaloneNode(t, NodeStackOptions{
		Name:              "Standalone-Sec",
		Env:               stdEnv,
		PassiveStandalone: true,
		OnPairPrompt: func(hubName, requesterIP, code string) {
			mu.Lock()
			capturedCode = code
			mu.Unlock()
		},
	})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Tunnel-Target"})

	// Local loopback paired client.
	localClient := hubStack.NewClient()
	localClient.PairViaSessionAndCode(t, hubEnv.AdminToken, "LocalAdmin", "ios", false)

	// Proxied caller (X-Forwarded-For) must be rejected 403 by isLocalAdminCaller on /gateway/hub/pair/{start,confirm}.
	proxied := localClient.Clone()
	proxied.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.42"
	if code, _, err := proxied.DoJSON(http.MethodPost, "/gateway/hub/pair/start", map[string]any{"target": std.Stack.URL()}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for proxied /gateway/hub/pair/start, got code=%d err=%v", code, err)
	}
	if code, _, err := proxied.DoJSON(http.MethodPost, "/gateway/hub/pair/confirm", map[string]any{"target": std.Stack.URL(), "code": "000000"}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for proxied /gateway/hub/pair/confirm, got code=%d err=%v", code, err)
	}

	// Relay E2EE caller on a ForceE2EE+SimulateRelay Hub must also be rejected 403 on /gateway/hub/pair/start.
	t.Run("RelayE2EERejected403", func(t *testing.T) {
		relayEnv := NewIsolatedEnv(t)
		relayHub := StartHubStack(t, GatewayStackOptions{
			Env:           relayEnv,
			Name:          "HotPairRelay-Hub",
			Headless:      true,
			ForceE2EE:     true,
			SimulateRelay: true,
		})
		pairCode, pErr := relayHub.IssuePairingCode()
		if pErr != nil {
			t.Fatalf("IssuePairingCode: %v", pErr)
		}
		relayClient := relayHub.NewClient()
		relayClient.ForwardedHeaders["X-Forwarded-For"] = "198.51.100.77"
		if _, pErr := relayClient.PairEncrypted(pairCode, "RelayCaller", "ios", ""); pErr != nil {
			t.Fatalf("PairEncrypted failed: %v", pErr)
		}
		rawPairStart, _ := json.Marshal(map[string]any{"target": std.Stack.URL()})
		if status, _, _, dErr := relayClient.DoE2EE(http.MethodPost, "/gateway/hub/pair/start", map[string]string{"Content-Type": "application/json"}, rawPairStart, true, false); dErr != nil || status != http.StatusForbidden {
			t.Fatalf("expected 403 for E2EE relay /gateway/hub/pair/start, got status=%d err=%v", status, dErr)
		}
	})

	// Tunnel target (*.tunnel.mgy.local) must be rejected 400.
	if code, body, err := localClient.DoJSON(http.MethodPost, "/gateway/hub/pair/start", map[string]any{
		"target": "http://" + tunNode.NodeID + ".tunnel.mgy.local",
	}, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for tunnel target in pair/start, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Public IP target must be rejected (non-200 error from validateLANTargetURL).
	if code, body, err := localClient.DoJSON(http.MethodPost, "/gateway/hub/pair/start", map[string]any{
		"target": "http://8.8.8.8:58900",
	}, nil); err != nil || code != http.StatusBadGateway {
		t.Fatalf("expected 502 for non-LAN public IP pair/start, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Start valid challenge on standalone node, then exhaust 3 wrong codes.
	var startResp hub.HubPairStartResult
	if code, body, err := localClient.DoJSON(http.MethodPost, "/gateway/hub/pair/start", map[string]any{
		"target": std.Stack.URL(),
	}, &startResp); err != nil || code != http.StatusOK || startResp.ChallengeID == "" {
		t.Fatalf("pair/start failed: code=%d err=%v body=%s", code, err, string(body))
	}

	mu.Lock()
	realCode := capturedCode
	mu.Unlock()
	wrongCode := "ZZZZZZ"
	if realCode == wrongCode {
		wrongCode = "AAAAAA"
	}

	for attempt, wantRemaining := range []int{2, 1, 0} {
		var errResp struct {
			Error             string `json:"error"`
			AttemptsRemaining int    `json:"attempts_remaining"`
		}
		code, body, err := localClient.DoJSON(http.MethodPost, "/gateway/hub/pair/confirm", map[string]any{
			"target":       std.Stack.URL(),
			"challenge_id": startResp.ChallengeID,
			"code":         wrongCode,
		}, &errResp)
		if err != nil || code != http.StatusUnauthorized || errResp.AttemptsRemaining != wantRemaining {
			t.Fatalf("attempt %d: expected 401 with attempts_remaining=%d, got code=%d err=%v body=%s",
				attempt+1, wantRemaining, code, err, string(body))
		}
	}

	// Challenge is invalidated after 3 wrong attempts: even the real code now fails 401.
	if code, body, err := localClient.DoJSON(http.MethodPost, "/gateway/hub/pair/confirm", map[string]any{
		"target":       std.Stack.URL(),
		"challenge_id": startResp.ChallengeID,
		"code":         realCode,
	}, nil); err != nil || code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after retry exhaustion even with real code, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F10_SelfUpdatePolicyAndConfirmBoundaries(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	m3WriteCachedUpdateVersion(t, hubEnv.DataDir, "v1.3.0-e2e")
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "SelfUpdSec-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	tunRO := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Self-RO", ReadOnly: true})
	tunRW := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Self-RW"})
	disNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "Self-Disabled"})
	if cfg, ok := hubStack.Hub.Store().GetNode(disNode.NodeID); ok {
		cfg.Enabled = false
		if _, err := hubStack.Hub.Store().UpsertNode(cfg); err != nil {
			t.Fatalf("disable node: %v", err)
		}
	}

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "SelfPhone", "ios", false)

	// ReadOnly blocks /gateway/self/update/apply via query OR body nodeId.
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/self/update/apply?node="+url.QueryEscape(tunRO.NodeID), map[string]any{"confirm": true}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on ReadOnly self/update/apply ?node=, got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/self/update/apply", map[string]any{"nodeId": tunRO.NodeID, "confirm": true}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on ReadOnly self/update/apply body nodeId, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Unknown node -> 404; disabled node -> 403.
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/self/update?node=unknown-xyz", nil, nil); err != nil || code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown node on self/update, got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/self/update?node="+url.QueryEscape(disNode.NodeID), nil, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled node on self/update, got code=%d err=%v body=%s", code, err, string(body))
	}

	// confirm:false -> 400; confirm:true on go test binary -> 400 CannotUpdateReason (safe, forwarded to tunRW).
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/self/update/apply?node="+url.QueryEscape(tunRW.NodeID), map[string]any{"confirm": false}, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 when confirm=false, got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/self/update/apply?node="+url.QueryEscape(tunRW.NodeID), map[string]any{"confirm": true}, nil); err != nil || code != http.StatusBadRequest || len(body) == 0 {
		t.Fatalf("expected 400 non-replaceable test binary from tunRW, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F10_AIAssistReadOnlyAndSSRFBoundaries(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	roEnv := NewNodeEnv(t)
	m3WriteCachedUpdateVersion(t, hubEnv.DataDir, "v1.3.0-e2e")
	// Pre-seed stepDetailTranslateEnabled: true on disk so tunRO loads it lazily while remaining ReadOnly.
	_ = os.WriteFile(filepath.Join(hubEnv.DataDir, "ai_assist_prefs.json"), []byte(`{"stepDetailTranslateEnabled":true,"titleTranslateLang":"zh-Hans"}`), 0600)

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "AIAssistSec-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})
	roLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: roEnv.WorkspaceRoot, NodeTag: "ai-sec-ro"})
	roLS.SetHandler("GetModelResponse", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"response": `[{"i":0,"t":"只读翻译"}]`})
	})
	tunRO := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "AI-Only-RO", Env: roEnv, MockLS: roLS, ReadOnly: true})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "AISecPhone", "ios", false)

	// Unscoped broadcast POST when all nodes are ReadOnly -> 403.
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/ai-assist/prefs", map[string]any{"titleTranslateEnabled": true}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 broadcasting prefs when all nodes ReadOnly, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Sensitive field targeting ReadOnly node -> 403.
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/ai-assist/prefs?node="+url.QueryEscape(tunRO.NodeID), map[string]any{
		"customApiKey": "sk-secret",
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 for sensitive prefs on ReadOnly node, got code=%d err=%v body=%s", code, err, string(body))
	}

	// SSRF guard on /gateway/ai-assist/models blocks LS port and cloud metadata 169.254.169.254.
	roLS.ResetRequests()
	for _, badURL := range []string{
		fmt.Sprintf("https://127.0.0.1:%d", roLS.Port),
		"http://169.254.169.254/latest/meta-data",
	} {
		var modelsResp struct {
			Error string `json:"error"`
		}
		code, body, err := client.DoJSON(http.MethodPost, "/gateway/ai-assist/models?node="+url.QueryEscape(tunRO.NodeID), map[string]any{
			"engineMode":    "openai",
			"customBaseUrl": badURL,
			"customApiKey":  "sk-ssrf",
		}, &modelsResp)
		if err != nil || code != http.StatusOK || modelsResp.Error == "" {
			t.Fatalf("expected SSRF error for %q, got code=%d err=%v body=%s", badURL, code, err, string(body))
		}
	}
	if len(roLS.Requests()) != 0 {
		t.Fatalf("expected zero requests hitting LS during SSRF check, got %d", len(roLS.Requests()))
	}

	// Read-only translate still succeeds on ReadOnly node.
	var trResp proxy.AIAssistTranslateResponse
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/ai-assist/translate?node="+url.QueryEscape(tunRO.NodeID), map[string]any{
		"targetLang": "zh-Hans",
		"items":      []map[string]any{{"id": "x1", "kind": "thought", "text": "Testing read-only translate."}},
	}, &trResp)
	if err != nil || code != http.StatusOK || trResp.Translations["x1"] != "只读翻译" {
		t.Fatalf("expected translate 200 on ReadOnly node, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F10_CascadePermissionsAndStarPolicyBypass(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "PermBypass-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	roLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "ro-perm"})
	roLS.AddCascade("cid-ro", "RO Session", "", nil)
	tunRO := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Perm-RO", MockLS: roLS, ReadOnly: true})

	rwEnv := NewNodeEnv(t)
	deniedDir := filepath.Join(rwEnv.WorkspaceRoot, "denied")
	rwLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: rwEnv.WorkspaceRoot, NodeTag: "rw-perm"})
	rwLS.AddCascade("cid-rw", "RW Session", "", nil)
	tunRW := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "Perm-RW",
		Env:       rwEnv,
		MockLS:    rwLS,
		DenyPaths: []string{deniedDir},
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "PermSecPhone", "ios", false)
	m3WarmCascadeIndex(t, client)

	// ReadOnly bypass via ?mgy_node= must be blocked 403.
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/cascade/permissions?mgy_node="+url.QueryEscape(tunRO.NodeID), map[string]any{
		"cascadeId": "cid-ro",
		"mode":      "auto",
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on ReadOnly permissions ?mgy_node=, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Invalid permission mode -> 400 on writable node.
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/cascade/permissions", map[string]any{
		"cascadeId": "cid-rw",
		"mode":      "bogus",
	}, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bogus permission mode, got code=%d err=%v body=%s", code, err, string(body))
	}

	// ReadOnly on /gateway/cascade/star -> 403.
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/cascade/star?node="+url.QueryEscape(tunRO.NodeID), map[string]any{
		"cascadeId": "cid-ro",
		"starred":   true,
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on ReadOnly star, got code=%d err=%v body=%s", code, err, string(body))
	}

	// DenyPaths on /gateway/cascade/star -> 403.
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/cascade/star?node="+url.QueryEscape(tunRW.NodeID), map[string]any{
		"cascadeId":    "cid-rw",
		"starred":      true,
		"workspaceUri": "file://" + filepath.ToSlash(filepath.Join(deniedDir, "a")),
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on DenyPaths star, got code=%d err=%v body=%s", code, err, string(body))
	}

	// ?node=local on headless Hub -> 404.
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/cascade/star?node=local", map[string]any{
		"cascadeId": "cid-rw",
		"starred":   true,
	}, nil); err != nil || code != http.StatusNotFound {
		t.Fatalf("expected 404 for ?node=local on headless Hub, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F10_ConfigSyncReadOnlyAndTargetLossFailClosed(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "ConfigSec-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	tunRO := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Cfg-RO", ReadOnly: true})
	lanRW := StartLANNode(t, hubStack, NodeStackOptions{Name: "Cfg-RW"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "CfgSecPhone", "ios", false)

	// ReadOnly blocks POST/PUT/DELETE across all 3 config-sync routes (query and body nodeId).
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPut, "/gateway/workflow-templates?node=" + url.QueryEscape(tunRO.NodeID), map[string]any{"templates": []any{}}},
		{http.MethodPost, "/gateway/workflow-templates", map[string]any{"nodeId": tunRO.NodeID, "templates": []any{}}},
		{http.MethodDelete, "/gateway/workflow-templates?mgy_node=" + url.QueryEscape(tunRO.NodeID), nil},
		{http.MethodPut, "/gateway/launchpad-shortcuts?node=" + url.QueryEscape(tunRO.NodeID), map[string]any{"items": []any{}}},
		{http.MethodDelete, "/gateway/launchpad-shortcuts?node=" + url.QueryEscape(tunRO.NodeID), nil},
		{http.MethodPut, "/gateway/model-preferences", map[string]any{"nodeId": tunRO.NodeID, "favoriteModel1": "m1"}},
		{http.MethodDelete, "/gateway/model-preferences?node=" + url.QueryEscape(tunRO.NodeID), nil},
	} {
		if code, body, err := client.DoJSON(tc.method, tc.path, tc.body, nil); err != nil || code != http.StatusForbidden {
			t.Fatalf("expected 403 for ReadOnly %s %s, got code=%d err=%v body=%s", tc.method, tc.path, code, err, string(body))
		}
	}

	// Unknown node -> 404.
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/workflow-templates?node=does-not-exist", nil, nil); err != nil || code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown node, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Stop lanRW -> explicit target fails closed with 502 (never silently falls back to tunRO).
	lanRW.Stack.Stop()
	if code, body, err := client.DoJSON(http.MethodPut, "/gateway/workflow-templates?node="+url.QueryEscape(lanRW.NodeID), map[string]any{
		"templates": []any{},
	}, nil); err != nil || code != http.StatusBadGateway {
		t.Fatalf("expected 502 for stopped explicit target node, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F10_ProceedDismissAndDesktopUpdateBoundaries(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "ProcDeskSec-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	roLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "pd-ro"})
	roLS.AddCascade("cid-pd-ro", "RO Proceed", "", nil)
	tunRO := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "PD-RO", MockLS: roLS, ReadOnly: true})
	tunRW := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "PD-RW"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "PDPhone", "ios", false)

	hubStack.PushCapture.Reset()
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/cascade/proceed/dismiss?node="+url.QueryEscape(tunRO.NodeID), map[string]any{
		"cascadeId":  "cid-pd-ro",
		"totalSteps": 2,
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on ReadOnly proceed/dismiss, got code=%d err=%v body=%s", code, err, string(body))
	}
	if got := len(hubStack.PushCapture.Payloads()); got != 0 {
		t.Fatalf("expected 0 push payloads when proceed/dismiss blocked 403, got %d", got)
	}

	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/cascade/proceed/dismiss?node="+url.QueryEscape(tunRW.NodeID), map[string]any{
		"cascadeId": "../bad",
	}, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid cascadeId on proceed/dismiss, got code=%d err=%v body=%s", code, err, string(body))
	}

	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/desktop/update/apply?node="+url.QueryEscape(tunRO.NodeID), map[string]any{
		"confirm": true,
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on ReadOnly desktop/update/apply, got code=%d err=%v body=%s", code, err, string(body))
	}

	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/desktop/update/apply?node="+url.QueryEscape(tunRW.NodeID), map[string]any{
		"confirm": false,
	}, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 when confirm=false on desktop/update/apply, got code=%d err=%v body=%s", code, err, string(body))
	}

	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/diagnostics/logs?node="+url.QueryEscape(tunRW.NodeID), map[string]any{}, nil); err != nil || code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for POST /gateway/diagnostics/logs, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F10_ArtifactSnapshotsAndWorktreePRDenyPaths(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "ArtPRDeny-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  500 * time.Millisecond,
		ListTimeout:   1000 * time.Millisecond,
	})

	tunRO := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "ArtPR-RO", ReadOnly: true})

	rwEnv := NewNodeEnv(t)
	secretDir := filepath.Join(rwEnv.WorkspaceRoot, "secret")
	_ = os.MkdirAll(secretDir, 0755)
	rwLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: rwEnv.WorkspaceRoot, NodeTag: "artpr-rw"})
	rwLS.AddCascade("cid-secret-cached", "Cached Secret", secretDir, nil)
	rwLS.AddHiddenSubagent("cid-secret-uncached", "cid-secret-cached", "Hidden Secret", secretDir)
	tunRW := StartTunnelNode(t, hubStack, NodeStackOptions{
		Name:      "ArtPR-RW",
		Env:       rwEnv,
		MockLS:    rwLS,
		DenyPaths: []string{secretDir},
	})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "ArtPRPhone", "ios", false)
	m3WarmCascadeIndex(t, client)
	rwLS.ResetRequests()

	// DenyPaths on artifacts/snapshots via file://?mgy_node= and EncodeNodePath.
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/artifacts/snapshots", map[string]any{
		"cascadeId":   "cid-secret-cached",
		"artifactUri": "file://" + filepath.ToSlash(filepath.Join(secretDir, "k.md")) + "?mgy_node=" + tunRW.NodeID,
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 DenyPaths on POST /gateway/artifacts/snapshots, got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := client.DoJSON(
		http.MethodGet,
		"/gateway/artifacts/snapshots?cascadeId=cid-secret-cached&artifactUri="+url.QueryEscape(hub.EncodeNodePath(tunRW.NodeID, filepath.Join(secretDir, "k.md"))),
		nil,
		nil,
	); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 DenyPaths on GET /gateway/artifacts/snapshots with EncodeNodePath, got code=%d err=%v body=%s", code, err, string(body))
	}

	// ReadOnly on /gateway/worktree/pr -> 403.
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/worktree/pr?node="+url.QueryEscape(tunRO.NodeID), map[string]any{
		"cascadeId": "cid-secret-cached",
		"title":     "blocked ro",
	}, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 ReadOnly on /gateway/worktree/pr, got code=%d err=%v body=%s", code, err, string(body))
	}

	// DenyPaths on /gateway/worktree/pr for both cached and uncached/hidden cascades -> 403 with 0 UpdatePRForWorktree calls.
	for _, cid := range []string{"cid-secret-cached", "cid-secret-uncached"} {
		if code, body, err := client.DoJSON(http.MethodPost, "/gateway/worktree/pr", map[string]any{
			"cascadeId": cid,
			"title":     "blocked secret",
		}, nil); err != nil || code != http.StatusForbidden {
			t.Fatalf("expected 403 DenyPaths on /gateway/worktree/pr (%s), got code=%d err=%v body=%s", cid, code, err, string(body))
		}
	}
	m3AssertNoLSRequests(t, rwLS, "tunRW after DenyPaths worktree/pr", "UpdatePRForWorktree")
}

// =========================================================================
// Feature F11 (Tier 2): Synthetic Slash Commands & /btw Corner Cases
// =========================================================================

func TestTier2_F11_BtwStartRejectsInvalidPayloadsBeforeStartCascade(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f11-t2-inv"})
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F11-T2-Hub1", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F11T2Phone1", "ios", false)
	ls.ResetRequests()

	invalidPayloads := []map[string]any{
		{"question": "", "slashCommands": []string{"btw"}},
		{"question": "bad media", "media": []map[string]any{{"inlineData": "%%%bad%%%", "mimeType": "image/png"}}},
		{"question": "bad att", "attachments": []map[string]any{{"id": "missing-att-id"}}},
		{"question": "bad cmd", "slashCommands": []string{"no-such-cmd"}},
	}
	for i, p := range invalidPayloads {
		if code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", p, nil); err != nil || code != http.StatusBadRequest {
			t.Fatalf("payload %d: expected 400, got code=%d err=%v body=%s", i, code, err, string(body))
		}
	}
	m3AssertNoLSRequests(t, ls, "invalid btw/start payloads", "StartCascade", "SendUserCascadeMessage")
}

func TestTier2_F11_BtwStartAllowsEmptyQuestionWithMediaOrAttachmentOrSlash(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f11-t2-eq"})
	ls.AddCascade("f11-eq-p", "EmptyQ Parent", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F11-T2-Hub2", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F11T2Phone2", "ios", false)
	att := m3UploadAttachment(t, client, "emptyq.txt", []byte("empty question attachment"), "text/plain", "")
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	cases := []map[string]any{
		{"parentCascadeId": "f11-eq-p", "question": "", "attachments": []map[string]any{{"id": att.ID}}},
		{"parentCascadeId": "f11-eq-p", "question": "", "media": []map[string]any{{"inlineData": m3ValidPNGBase64(), "mimeType": "image/png"}}},
		{"parentCascadeId": "f11-eq-p", "question": "", "slashCommands": []string{"btw", "plan"}},
	}
	seenIDs := map[string]bool{}
	for i, req := range cases {
		var out struct {
			CascadeID string `json:"cascadeId"`
		}
		code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", req, &out)
		if err != nil || code != http.StatusOK || out.CascadeID == "" {
			t.Fatalf("case %d: expected 200 with cascadeId, got code=%d err=%v body=%s", i, code, err, string(body))
		}
		if seenIDs[out.CascadeID] {
			t.Fatalf("duplicate cascadeId %q", out.CascadeID)
		}
		seenIDs[out.CascadeID] = true
	}
	if got := len(ls.RequestsFor("StartCascade")); got != 3 {
		t.Fatalf("expected 3 StartCascade calls, got %d", got)
	}
	if got := len(ls.RequestsFor("SendUserCascadeMessage")); got != 3 {
		t.Fatalf("expected 3 SendUserCascadeMessage calls, got %d", got)
	}
}

func TestTier2_F11_SendUserCascadeMessageRejectsEmptyLegacyBtwWithoutCallingLS(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f11-t2-el"})
	ls.AddCascade("f11-empty-legacy", "Empty Legacy", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F11-T2-Hub3", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F11T2Phone3", "ios", false)
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	rawBody, _ := json.Marshal(map[string]any{
		"cascadeId": "f11-empty-legacy",
		"items": []map[string]any{
			{"item": map[string]any{"slashCommand": map[string]any{"info": map[string]any{"name": "btw"}}}},
		},
	})
	resp, body, err := client.Do(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", rawBody, map[string]string{
		"Content-Type": "application/json",
	})
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty legacy /btw, got resp=%v err=%v body=%s", resp, err, string(body))
	}
	if got := resp.Header.Get("X-Mgy-Error"); got != "invalid_slash_command" {
		t.Fatalf("expected X-Mgy-Error=invalid_slash_command, got %q", got)
	}
	m3AssertNoLSRequests(t, ls, "empty legacy /btw", "StartCascade", "SendUserCascadeMessage")
}

func TestTier2_F11_LegacyBtwInsideExistingSideQuestionDoesNotNestStartCascade(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f11-t2-nest"})
	ls.AddCascade("f11-nest-p", "Nest Parent", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F11-T2-Hub4", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F11T2Phone4", "ios", false)
	m3WarmCascadeIndex(t, client)

	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f11-nest-p",
		"question":        "initial side",
	}, &startOut)
	if err != nil || code != http.StatusOK || startOut.CascadeID == "" {
		t.Fatalf("btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}
	ls.ResetRequests()

	code, body, err = client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{
			"cascadeId": startOut.CascadeID,
			"items": []map[string]any{
				{"item": map[string]any{"slashCommand": map[string]any{"info": map[string]any{"name": "btw"}}}},
				{"text": " follow up"},
			},
		},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("legacy /btw inside existing side question failed: code=%d err=%v body=%s", code, err, string(body))
	}
	m3AssertNoLSRequests(t, ls, "nested btw inside side question", "StartCascade")
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	cid, _, _ := m3ExtractSendUserMessage(t, msgReqs[0])
	if cid != startOut.CascadeID || strings.Contains(string(msgReqs[0].Body), `"btw"`) || !strings.Contains(string(msgReqs[0].Body), "follow up") {
		t.Fatalf("expected cleaned follow up directly on %q, got cid=%q body=%s", startOut.CascadeID, cid, string(msgReqs[0].Body))
	}
}

func TestTier2_F11_BtwStartRejectsOversizedOrCorruptJSONBody(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f11-t2-corrupt"})
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F11-T2-Hub5", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F11T2Phone5", "ios", false)
	ls.ResetRequests()

	if code, _, err := client.DoJSON(http.MethodGet, "/gateway/btw/start", nil, nil); err != nil || code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET /gateway/btw/start, got code=%d err=%v", code, err)
	}
	if code, _, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", "{bad", nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed JSON, got code=%d err=%v", code, err)
	}
	if code, _, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", "", nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty JSON body, got code=%d err=%v", code, err)
	}
	corruptPNG := base64.StdEncoding.EncodeToString([]byte("this-is-definitely-not-a-valid-png-image"))
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"question": "corrupt image",
		"media":    []map[string]any{{"inlineData": corruptPNG, "mimeType": "image/png"}},
	}, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for corrupt inline PNG bytes, got code=%d err=%v body=%s", code, err, string(body))
	}

	// Oversized JSON (>50 MiB): router.go:1674 truncates at 50 MiB LimitReader -> btw.go returns 400
	// (or 413 if btwMaxBodyBytes triggers directly), with zero LS calls.
	const targetOversized = 50*1024*1024 + 1024
	const jsonPrefix = `{"question":"`
	const jsonSuffix = `"}`
	oversized := make([]byte, targetOversized)
	copy(oversized, jsonPrefix)
	for i := len(jsonPrefix); i < targetOversized-len(jsonSuffix); i++ {
		oversized[i] = 'a'
	}
	copy(oversized[targetOversized-len(jsonSuffix):], jsonSuffix)
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", oversized, nil); err != nil ||
		(code != http.StatusBadRequest && code != http.StatusRequestEntityTooLarge) {
		t.Fatalf("expected 400 or 413 for oversized >50MiB JSON body, got code=%d err=%v body=%s", code, err, string(body))
	}

	m3AssertNoLSRequests(t, ls, "oversized or corrupt btw/start requests", "StartCascade", "SendUserCascadeMessage")
}

func TestTier2_F11_BtwStartDuplicateSlashCommandsDeduplicatedAndCaseInsensitive(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f11-t2-dup"})
	ls.AddCascade("f11-dup-p", "Dup Parent", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F11-T2-Hub6", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F11T2Phone6", "ios", false)
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f11-dup-p",
		"question":        "check",
		"slashCommands": []any{
			"/BTW",
			"btw",
			"/plan",
			"plan",
			map[string]any{"info": map[string]any{"name": "plan"}},
		},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("btw/start duplicate slash commands failed: code=%d err=%v body=%s", code, err, string(body))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	raw := string(msgReqs[0].Body)
	if count := strings.Count(raw, `"Plan mode"`); count != 1 {
		t.Fatalf("expected plan modelFacingText once, got %d in %s", count, raw)
	}
	if strings.Contains(strings.ToLower(raw), `"name":"btw"`) {
		t.Fatalf("did not expect btw command in LS payload: %s", raw)
	}
}

// =========================================================================
// Feature F12 (Tier 2): /btw Context Items Boundary Cases
// =========================================================================

func TestTier2_F12_BtwStartEmptyAndNilContextItemsLeaveItemsClean(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f12-t2-clean"})
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F12-T2-Hub1", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F12T2Phone1", "ios", false)
	ls.ResetRequests()

	for _, ctxVal := range []any{[]any{}, nil} {
		code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
			"question":     "clean check",
			"contextItems": ctxVal,
		}, nil)
		if err != nil || code != http.StatusOK {
			t.Fatalf("btw/start with contextItems=%v failed: code=%d err=%v body=%s", ctxVal, code, err, string(body))
		}
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 2 {
		t.Fatalf("expected 2 SendUserCascadeMessage calls, got %d", len(msgReqs))
	}
	for i, r := range msgReqs {
		_, bodyMap, items := m3ExtractSendUserMessage(t, r)
		if _, hasCtx := bodyMap["contextItems"]; hasCtx {
			t.Fatalf("call %d leaked contextItems: %s", i, string(r.Body))
		}
		if len(items) != 1 || items[0]["text"] == "" {
			t.Fatalf("call %d expected 1 clean text item, got %+v", i, items)
		}
	}
}

func TestTier2_F12_BtwStartMalformedContextItemsOnlyRejectedWith400NoOrphan(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f12-t2-mal"})
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F12-T2-Hub2", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F12T2Phone2", "ios", false)
	ls.ResetRequests()

	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"question": "",
		"contextItems": []any{
			"not-an-object",
			map[string]any{"type": "file"},
			map[string]any{"type": "conversation", "label": "missing-id"},
			map[string]any{"type": "link", "url": "   "},
		},
	}, nil)
	if err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed contextItems-only, got code=%d err=%v body=%s", code, err, string(body))
	}
	m3AssertNoLSRequests(t, ls, "malformed contextItems only", "StartCascade", "SendUserCascadeMessage")
}

func TestTier2_F12_BtwStartMixedValidAndMalformedContextItemsPreservesValidOnes(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f12-t2-mix"})
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F12-T2-Hub3", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F12T2Phone3", "ios", false)
	ls.ResetRequests()

	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"question": "mixed",
		"contextItems": []any{
			"bad",
			map[string]any{"type": "conversation"},
			map[string]any{"type": "dir", "path": "/repo/valid-dir"},
			map[string]any{"type": "file", "uri": "file:///repo/valid.go"},
		},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("btw/start mixed contextItems failed: code=%d err=%v body=%s", code, err, string(body))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	raw := string(msgReqs[0].Body)
	if !strings.Contains(raw, `"directory":{"absoluteUri":"file:///repo/valid-dir"}`) || !strings.Contains(raw, `"file":{"absoluteUri":"file:///repo/valid.go"}`) {
		t.Fatalf("expected valid directory and file preserved, got %s", raw)
	}
}

func TestTier2_F12_BtwStartContextItemsCombinedWithAllRichFields(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f12-t2-rich"})
	ls.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "plan", "type": "SLASH_COMMAND_TYPE_SYSTEM", "modelFacingText": "<PLAN>"}, "title": "Plan"},
	}
	ls.AddCascade("f12-rich-p", "Rich Parent", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F12-T2-Hub4", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F12T2Phone4", "ios", false)
	att := m3UploadAttachment(t, client, "combo.txt", []byte("combo bytes"), "text/plain", "")
	m3WarmCascadeIndex(t, client)
	ls.ResetRequests()

	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f12-rich-p",
		"question":        "Check combo",
		"quote":           "combo quote",
		"attachments":     []map[string]any{{"id": att.ID}},
		"media":           []map[string]any{{"inlineData": m3ValidPNGBase64(), "mimeType": "image/png"}},
		"slashCommands":   []string{"btw", "plan"},
		"contextItems": []map[string]any{
			{"type": "file", "path": "/repo/combo.go"},
			{"type": "conversation", "cascadeId": "prev-combo"},
		},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("btw/start combined rich fields failed: code=%d err=%v body=%s", code, err, string(body))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	_, msgBody, items := m3ExtractSendUserMessage(t, msgReqs[0])
	if _, ok := msgBody["attachments"]; ok {
		t.Fatalf("attachments leaked to LS")
	}
	if _, ok := msgBody["contextItems"]; ok {
		t.Fatalf("contextItems leaked to LS")
	}
	if !m3ItemsContainModelFacingText(items, "<PLAN>") {
		t.Fatalf("expected expanded <PLAN> modelFacingText in combined payload: %+v", items)
	}
	raw := string(msgReqs[0].Body)
	for _, want := range []string{"Check combo", "combo quote", "combo.txt", "file:///repo/combo.go", `"id":"prev-combo"`} {
		if !strings.Contains(raw, want) {
			t.Fatalf("expected %q in combined LS payload: %s", want, raw)
		}
	}
}

func TestTier2_F12_BtwContextItemsAliasTypesFolderCascadeChatUrl(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f12-t2-alias"})
	hubStack := StartHubStack(t, GatewayStackOptions{Env: env, Name: "F12-T2-Hub5", MockLS: ls})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, env.AdminToken, "F12T2Phone5", "ios", false)
	ls.ResetRequests()

	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"question": "aliases",
		"contextItems": []map[string]any{
			{"type": "FOLDER", "path": "/repo/dir-alias"},
			{"type": "CASCADE", "cascadeId": "cas-alias"},
			{"type": "URL", "url": "https://alias.example.com"},
			{"path": "/repo/default.go"},
		},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("btw/start alias contextItems failed: code=%d err=%v body=%s", code, err, string(body))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	raw := string(msgReqs[0].Body)
	for _, want := range []string{
		`"directory":{"absoluteUri":"file:///repo/dir-alias"}`,
		`"conversation":{"id":"cas-alias"}`,
		`"link":{"url":"https://alias.example.com"}`,
		`"file":{"absoluteUri":"file:///repo/default.go"}`,
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("expected %s in alias payload: %s", want, raw)
		}
	}
}

func TestTier2_F12_BtwReplyOverE2EEPreservesContextItems(t *testing.T) {
	env := NewIsolatedEnv(t)
	ls := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: env.WorkspaceRoot, NodeTag: "f12-t2-e2ee"})
	ls.AddCascade("f12-e2ee-p", "E2EE Parent", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           env,
		Name:          "F12-T2-E2EE-Hub",
		MockLS:        ls,
		ForceE2EE:     true,
		SimulateRelay: true,
	})

	pairCode, err := hubStack.IssuePairingCode()
	if err != nil || pairCode == "" {
		t.Fatalf("IssuePairingCode failed: code=%q err=%v", pairCode, err)
	}
	rc := hubStack.NewClient()
	if _, err := rc.PairEncrypted(pairCode, "E2EEPhone", "ios", ""); err != nil {
		t.Fatalf("PairEncrypted failed: %v", err)
	}

	startPayload, _ := json.Marshal(map[string]any{"parentCascadeId": "f12-e2ee-p", "question": "e2ee start"})
	status, _, respBody, err := rc.DoE2EE(http.MethodPost, "/gateway/btw/start", map[string]string{"Content-Type": "application/json"}, startPayload, true, false)
	if err != nil || status != http.StatusOK {
		t.Fatalf("E2EE btw/start failed: status=%d err=%v body=%s", status, err, string(respBody))
	}
	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	_ = json.Unmarshal(respBody, &startOut)
	ls.ResetRequests()

	replyPayload, _ := json.Marshal(map[string]any{
		"cascadeId": startOut.CascadeID,
		"text":      "e2ee reply",
		"contextItems": []map[string]any{
			{"type": "file", "path": "/repo/e2ee.go"},
			{"type": "dir", "path": "/repo/e2ee-dir"},
		},
	})
	status, _, respBody, err = rc.DoE2EE(http.MethodPost, "/gateway/btw/reply", map[string]string{"Content-Type": "application/json"}, replyPayload, true, false)
	if err != nil || status != http.StatusOK {
		t.Fatalf("E2EE btw/reply failed: status=%d err=%v body=%s", status, err, string(respBody))
	}
	msgReqs := ls.RequestsFor("SendUserCascadeMessage")
	if len(msgReqs) != 1 {
		t.Fatalf("expected 1 SendUserCascadeMessage, got %d", len(msgReqs))
	}
	raw := string(msgReqs[0].Body)
	if !strings.Contains(raw, "e2ee reply") || !strings.Contains(raw, "file:///repo/e2ee.go") || !strings.Contains(raw, "file:///repo/e2ee-dir") {
		t.Fatalf("expected E2EE reply + contextItems preserved, got %s", raw)
	}
}

// =========================================================================
// Feature F13 (Tier 2): cascadeId Fail-Closed, Disabled/Removed & Concurrency
// =========================================================================

func TestTier2_F13_IndexedCascadeOnDisabledNodeFailsClosed(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "hub"})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F13-Dis-Hub",
		MockLS:        hubLS,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   800 * time.Millisecond,
	})

	lanLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "dis-lan"})
	lanLS.AddCascade("f13-dis-lan-1", "LAN Chat", "", nil)
	lanNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "F13-Dis-LAN", MockLS: lanLS})

	tunLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "dis-tun"})
	tunLS.AddCascade("f13-dis-tun-1", "Tun Chat", "", nil)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "F13-Dis-Tun", MockLS: tunLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "DisPhone", "ios", false)
	m3WarmCascadeIndex(t, client)

	cfg, ok := hubStack.Hub.Store().GetNode(lanNode.NodeID)
	if !ok {
		t.Fatalf("lanNode not found in store")
	}
	cfg.Enabled = false
	if _, err := hubStack.Hub.Store().UpsertNode(cfg); err != nil {
		t.Fatalf("disable lanNode: %v", err)
	}

	hubLS.ResetRequests()
	tunLS.ResetRequests()

	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "f13-dis-lan-1", "items": []map[string]any{{"text": "should fail closed"}}},
		nil,
	)
	if err != nil || (code != http.StatusForbidden && code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 403/404/503 fail-closed for disabled node cascade, got code=%d err=%v body=%s", code, err, string(body))
	}
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId=f13-dis-lan-1", nil, nil)
	if err != nil || (code != http.StatusForbidden && code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 403/404/503 fail-closed on GET messages for disabled node cascade, got code=%d err=%v body=%s", code, err, string(body))
	}
	m3AssertNoLSRequests(t, hubLS, "hubLS", "SendUserCascadeMessage")
	m3AssertNoLSRequests(t, tunLS, "tunLS", "SendUserCascadeMessage")
}

func TestTier2_F13_IndexedCascadeOnRemovedNodeFailsClosed(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "hub"})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F13-Rem-Hub",
		MockLS:        hubLS,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   800 * time.Millisecond,
	})

	lanLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "rem-lan"})
	lanLS.AddCascade("f13-rem-lan-1", "LAN Chat", "", nil)
	lanNode := StartLANNode(t, hubStack, NodeStackOptions{Name: "F13-Rem-LAN", MockLS: lanLS})

	tunLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "rem-tun"})
	tunLS.AddCascade("f13-rem-tun-1", "Tun Chat", "", nil)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "F13-Rem-Tun", MockLS: tunLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "RemPhone", "ios", false)
	m3WarmCascadeIndex(t, client)

	if code, body, err := client.DoJSON(http.MethodDelete, "/gateway/hub/nodes/"+url.PathEscape(lanNode.NodeID), nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("DELETE node failed: code=%d err=%v body=%s", code, err, string(body))
	}

	hubLS.ResetRequests()
	tunLS.ResetRequests()

	for _, tc := range []struct {
		path string
		body any
	}{
		{"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage", map[string]any{"cascadeId": "f13-rem-lan-1", "items": []map[string]any{{"text": "hi"}}}},
		{"/gateway/cascade/star", map[string]any{"cascadeId": "f13-rem-lan-1", "starred": true}},
		{"/gateway/subagent/stop", map[string]any{"conversationId": "f13-rem-lan-1"}},
	} {
		code, body, err := client.DoJSON(http.MethodPost, tc.path, tc.body, nil)
		if err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
			t.Fatalf("expected 404/503 fail-closed on %s for removed node cascade, got code=%d err=%v body=%s", tc.path, code, err, string(body))
		}
	}
	m3AssertNoLSRequests(t, hubLS, "hubLS", "SendUserCascadeMessage", "UpdateConversationAnnotations", "ForceStopCascadeTree")
	m3AssertNoLSRequests(t, tunLS, "tunLS", "SendUserCascadeMessage", "UpdateConversationAnnotations", "ForceStopCascadeTree")
}

func TestTier2_F13_SecondaryRoutesWithMissingCascadeIdFailClosed(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "hub"})
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F13-Sec-Hub",
		MockLS:        hubLS,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   800 * time.Millisecond,
	})
	tunNode := StartTunnelNode(t, hubStack, NodeStackOptions{Name: "F13-Sec-Tun"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "SecPhone", "ios", false)
	hubLS.ResetRequests()
	tunNode.MockLS.ResetRequests()

	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/subagent/stop", map[string]any{"conversationId": "sub-missing"}, nil); err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 on /gateway/subagent/stop(sub-missing), got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/artifacts/snapshots?cascadeId=cid-missing", nil, nil); err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 on /gateway/artifacts/snapshots(cid-missing), got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/worktree/pr", map[string]any{"cascadeId": "cid-missing", "title": "x"}, nil); err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 on /gateway/worktree/pr(cid-missing), got code=%d err=%v body=%s", code, err, string(body))
	}

	m3AssertNoLSRequests(t, hubLS, "hubLS", "ForceStopCascadeTree", "GetArtifactSnapshots", "UpdatePRForWorktree")
	m3AssertNoLSRequests(t, tunNode.MockLS, "tunLS", "ForceStopCascadeTree", "GetArtifactSnapshots", "UpdatePRForWorktree")
}

func TestTier2_F13_TunnelProbeHardTimeoutCeilingAndLANFastFail(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)

	var lanDelayMu sync.RWMutex
	var lanDelay time.Duration
	setLANDelay := func(d time.Duration) {
		lanDelayMu.Lock()
		lanDelay = d
		lanDelayMu.Unlock()
	}
	getLANDelay := func() time.Duration {
		lanDelayMu.RLock()
		defer lanDelayMu.RUnlock()
		return lanDelay
	}
	waitLANDelay := func(r *http.Request) bool {
		d := getLANDelay()
		if d <= 0 {
			return true
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-timer.C:
			return true
		case <-r.Context().Done():
			return false
		}
	}

	// Use a Proxy-free httptest.Server for the static LAN node so Ceil-LAN and Ceil-Tun do not
	// coalesce on the package-global proxy.trajFlights map in single-process E2E tests.
	lanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway/status":
			writeJSONResp(w, http.StatusOK, map[string]any{"status": "connected", "gatewayName": "Ceil-LAN"})
		case "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories":
			if !waitLANDelay(r) {
				return
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"trajectorySummaries": map[string]any{}})
		case "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory":
			if !waitLANDelay(r) {
				return
			}
			writeJSONResp(w, http.StatusNotFound, map[string]any{"code": "not_found", "message": "cascade not found"})
		default:
			writeJSONResp(w, http.StatusNotFound, map[string]any{"error": "not found"})
		}
	}))
	t.Cleanup(lanSrv.Close)

	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F13-Ceiling-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		StaticNodes:   []string{"ceil-lan=" + lanSrv.URL},
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   800 * time.Millisecond,
	})
	WaitForNodeOnline(t, hubStack, "ceil-lan", false, 6*time.Second)

	tunLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "ceil-tun"})
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Ceil-Tun", MockLS: tunLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "CeilPhone", "ios", false)

	// (a) Slow LAN node (2.5s) does NOT stall Hub beyond LAN probe timeout (400ms + 800ms = 1.2s) when tunnel responds 404 quickly.
	setLANDelay(2500 * time.Millisecond)
	start := time.Now()
	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory",
		map[string]any{"cascadeId": "cid-missing-fastfail"},
		nil,
	)
	elapsed := time.Since(start)
	setLANDelay(0)
	if err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 for missing cascade, got code=%d err=%v body=%s", code, err, string(body))
	}
	if elapsed >= 2200*time.Millisecond {
		t.Fatalf("expected LAN probe fast-fail (<2.2s), took %v", elapsed)
	}

	// (b) Hung tunnel node (10s) honors caller 600ms context deadline cleanly with zero hangs on cleanup.
	tunLS.SetDelay("GetCascadeTrajectory", 10*time.Second)
	defer tunLS.SetDelay("GetCascadeTrajectory", 0)

	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		hubStack.URL()+"/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory",
		strings.NewReader(`{"cascadeId":"cid-hung-tunnel"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+client.Token)
	_, callErr := client.HTTPClient.Do(req)
	if callErr == nil {
		t.Fatalf("expected client request to abort at 600ms context deadline when tunnel LS hangs 10s")
	}
}

func TestTier2_F13_LocalCascadeInHeadlessModeAndFilterExclusionFailClosed(t *testing.T) {
	// (a) Non-headless Hub creates cid-loc -> RestartHubStack in Headless mode -> cid-loc must fail closed (404/503, not 502).
	hubEnv := NewIsolatedEnv(t)
	hubLS := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: hubEnv.WorkspaceRoot, NodeTag: "hl-loc"})
	hubLS.AddCascade("cid-loc", "Local Before Headless", "", nil)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F13-HL-Hub",
		MockLS:       hubLS,
		ProbeTimeout: 400 * time.Millisecond,
		ListTimeout:  800 * time.Millisecond,
	})
	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "HLPhone", "ios", false)
	m3WarmCascadeIndex(t, client)

	restarted := RestartHubStack(t, hubStack, GatewayStackOptions{
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		MockLS:        nil,
		ProbeTimeout:  400 * time.Millisecond,
		ListTimeout:   800 * time.Millisecond,
	})
	// Re-use same paired token against restarted Hub (same AuthStorePath).
	rc := restarted.NewClient()
	rc.Token = client.Token
	rc.DeviceID = client.DeviceID

	// (b) Add two tunnel nodes, filter to tunA, request cid-on-tunB -> must NOT execute on tunA or tunB.
	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "filt-a"})
	tunA := StartTunnelNode(t, restarted, NodeStackOptions{Name: "Filt-A", MockLS: lsA})
	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "filt-b"})
	lsB.AddCascade("cid-on-tunB", "Excluded TunB", "", nil)
	_ = StartTunnelNode(t, restarted, NodeStackOptions{Name: "Filt-B", MockLS: lsB})

	lsA.ResetRequests()
	lsB.ResetRequests()
	code, body, err := rc.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "cid-loc", "items": []map[string]any{{"text": "stale local"}}},
		nil,
	)
	if err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 fail-closed for local cascade in headless mode, got code=%d err=%v body=%s", code, err, string(body))
	}
	m3AssertNoLSRequests(t, lsA, "tunA must not receive headless cid-loc", "SendUserCascadeMessage")
	m3AssertNoLSRequests(t, lsB, "tunB must not receive headless cid-loc", "SendUserCascadeMessage")

	var filterResp struct {
		Status       string `json:"status"`
		ActiveFilter string `json:"active_filter"`
	}
	if code, body, err := rc.DoJSON(http.MethodPost, "/gateway/hub/filter", map[string]any{"node_id": tunA.NodeID}, &filterResp); err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/hub/filter failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if filterResp.ActiveFilter != tunA.NodeID {
		t.Fatalf("expected active_filter=%q, got %q", tunA.NodeID, filterResp.ActiveFilter)
	}

	lsA.ResetRequests()
	lsB.ResetRequests()
	code, body, err = rc.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "cid-on-tunB", "items": []map[string]any{{"text": "excluded"}}},
		nil,
	)
	if err != nil || (code != http.StatusNotFound && code != http.StatusForbidden && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/403/503 fail-closed for filter-excluded cid-on-tunB, got code=%d err=%v body=%s", code, err, string(body))
	}
	m3AssertNoLSRequests(t, lsA, "filtered-in tunA must not receive cid-on-tunB", "SendUserCascadeMessage")
	m3AssertNoLSRequests(t, lsB, "filtered-out tunB must not receive cid-on-tunB", "SendUserCascadeMessage")
}

func TestTier2_F13_ConcurrentMixedLatencyHiddenProbesAndCacheHit(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F13-Conc-Hub",
		Headless:      true,
		UseTLS:        true,
		TunnelEnabled: true,
		ProbeTimeout:  600 * time.Millisecond,
		ListTimeout:   1200 * time.Millisecond,
	})

	lanLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "conc-lan"})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Conc-LAN", MockLS: lanLS})

	tunLS := NewMockLanguageServer(t, MockLSOptions{NodeTag: "conc-tun"})
	tunLS.AddCascade("cid-conc-p", "Conc Parent", "", nil)
	tunLS.AddHiddenSubagent("sub-conc-1", "cid-conc-p", "Conc Hidden", "")
	tunLS.SetDelay("GetCascadeTrajectory", 2000*time.Millisecond)
	_ = StartTunnelNode(t, hubStack, NodeStackOptions{Name: "Conc-Tun", MockLS: tunLS})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "ConcPhone", "ios", false)

	const workers = 10
	var wg sync.WaitGroup
	errs := make(chan string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c := client.Clone()
			code, body, err := c.DoJSON(
				http.MethodPost,
				"/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory",
				map[string]any{"cascadeId": "sub-conc-1"},
				nil,
			)
			if err != nil || code != http.StatusOK {
				errs <- fmt.Sprintf("worker %d: code=%d err=%v body=%s", idx, code, err, string(body))
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}

	// Subsequent SendUserCascadeMessage uses cached cascadeIndex without re-probing lanLS.
	tunLS.SetDelay("GetCascadeTrajectory", 0)
	lanLS.ResetRequests()
	start := time.Now()
	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/SendUserCascadeMessage",
		map[string]any{"cascadeId": "sub-conc-1", "items": []map[string]any{{"text": "cached hit"}}},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("post-probe SendUserCascadeMessage failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Fatalf("expected fast cached hit (<500ms), took %v", elapsed)
	}
	m3AssertNoLSRequests(t, lanLS, "lanLS on cached hit", "GetAllCascadeTrajectories", "GetCascadeTrajectory")
}

// =========================================================================
// Feature F14 (Tier 2): /btw Hub Routing & cascadeIndex Corner Cases
// =========================================================================

func TestTier2_F14_BtwReplyAttachmentReplicationRewritePathAndReuseCache(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F14-T2-Hub1",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "f14-t2-a"})
	lsA.AddCascade("f14-att-cache-p", "Cache Parent", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-Cache", Env: NewNodeEnv(t), MockLS: lsA})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F14T2Phone1", "ios", false)
	m3WarmCascadeIndex(t, client)

	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f14-att-cache-p",
		"question":        "start",
	}, &startOut)
	if err != nil || code != http.StatusOK {
		t.Fatalf("btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}

	att := m3UploadAttachment(t, client, "cache-test.txt", []byte("cached replication payload"), "text/plain", "")
	past1 := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(att.Path, past1, past1); err != nil {
		t.Fatalf("chtimes att past1: %v", err)
	}

	// Call #1: replicates Hub-staged attachment to NodeA (refreshes att.Path ModTime via remote HandleAttachmentUpload).
	lsA.ResetRequests()
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId":   startOut.CascadeID,
		"message":     "first reply",
		"attachments": []map[string]any{{"id": att.ID}},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("first btw/reply failed: code=%d err=%v body=%s", code, err, string(body))
	}
	st1, err := os.Stat(att.Path)
	if err != nil || !st1.ModTime().After(past1.Add(30*time.Minute)) {
		t.Fatalf("expected attachment replicated on first btw/reply (ModTime %v -> %v, err=%v)", past1, st1.ModTime(), err)
	}
	if reqs1 := lsA.RequestsFor("SendUserCascadeMessage"); len(reqs1) != 1 || !strings.Contains(string(reqs1[0].Body), "cache-test.txt") {
		t.Fatalf("expected cache-test.txt in first btw/reply, got %+v", reqs1)
	}

	// Call #2: reuses replication cache without re-uploading to NodeA (ModTime remains untouched at past2).
	past2 := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(att.Path, past2, past2); err != nil {
		t.Fatalf("chtimes att past2: %v", err)
	}
	lsA.ResetRequests()
	code, body, err = client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId":   startOut.CascadeID,
		"message":     "second reply",
		"attachments": []map[string]any{{"id": att.ID}},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("second btw/reply failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if st2, sErr := os.Stat(att.Path); sErr != nil || !st2.ModTime().Equal(past2) {
		t.Fatalf("expected attachment replication cache reuse without re-upload (ModTime want=%v got=%v err=%v)", past2, st2.ModTime(), sErr)
	}
	if reqs2 := lsA.RequestsFor("SendUserCascadeMessage"); len(reqs2) != 1 || !strings.Contains(string(reqs2[0].Body), "cache-test.txt") {
		t.Fatalf("expected cache-test.txt in second btw/reply, got %+v", reqs2)
	}
}

func TestTier2_F14_BtwReplyMissingHubAttachmentDoesNotFail502WhenUploadedDirectlyToRemote(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F14-T2-Hub2",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "f14-t2-dir"})
	lsA.AddCascade("f14-direct-p", "Direct Parent", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-Direct", Env: NewNodeEnv(t), MockLS: lsA})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F14T2Phone2", "ios", false)
	m3WarmCascadeIndex(t, client)

	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f14-direct-p",
		"question":        "start",
	}, &startOut)
	if err != nil || code != http.StatusOK {
		t.Fatalf("btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// Upload directly targeting cascadeId (bypasses Hub local attachment registry).
	att := m3UploadAttachment(t, client, "direct.txt", []byte("direct payload"), "text/plain", "cascadeId="+url.QueryEscape(startOut.CascadeID))
	lsA.ResetRequests()

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId":   startOut.CascadeID,
		"message":     "direct att",
		"attachments": []map[string]any{{"id": att.ID}},
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 for direct remote attachment on btw/reply, got code=%d err=%v body=%s", code, err, string(body))
	}
	if reqs := lsA.RequestsFor("SendUserCascadeMessage"); len(reqs) != 1 || !strings.Contains(string(reqs[0].Body), "direct.txt") {
		t.Fatalf("expected direct.txt forwarded to NodeA LS, got %+v", reqs)
	}
}

func TestTier2_F14_BtwReplyAttachmentReplicationFails502WhenTargetNodeUnreachable(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F14-T2-Hub3",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "f14-t2-502"})
	lsA.AddCascade("f14-502-p", "502 Parent", "", nil)
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-502", Env: NewNodeEnv(t), MockLS: lsA})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F14T2Phone3", "ios", false)
	m3WarmCascadeIndex(t, client)

	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f14-502-p",
		"question":        "start",
	}, &startOut)
	if err != nil || code != http.StatusOK {
		t.Fatalf("btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}

	att := m3UploadAttachment(t, client, "fail502.txt", []byte("offline payload"), "text/plain", "")
	nodeA.Stack.Stop()

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId":   startOut.CascadeID,
		"message":     "offline node",
		"attachments": []map[string]any{{"id": att.ID}},
	}, nil)
	if err != nil || code != http.StatusBadGateway || !strings.Contains(string(body), "failed to transfer attachment") {
		t.Fatalf("expected 502 with attachment transfer failure message, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F14_BtwReplyForbiddenOnReadOnlyNodeEvenWithAttachment(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F14-T2-Hub4",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "f14-t2-ro"})
	lsA.AddCascade("f14-ro-p", "RO Parent", "", nil)
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-RO-Rep", MockLS: lsA})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F14T2Phone4", "ios", false)
	m3WarmCascadeIndex(t, client)

	var startOut struct {
		CascadeID string `json:"cascadeId"`
	}
	code, body, err := client.DoJSON(http.MethodPost, "/gateway/btw/start", map[string]any{
		"parentCascadeId": "f14-ro-p",
		"question":        "start",
	}, &startOut)
	if err != nil || code != http.StatusOK {
		t.Fatalf("btw/start failed: code=%d err=%v body=%s", code, err, string(body))
	}

	att := m3UploadAttachment(t, client, "ro.txt", []byte("blocked"), "text/plain", "")
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(att.Path, past, past); err != nil {
		t.Fatalf("chtimes att: %v", err)
	}
	SetNodePolicy(t, hubStack, nodeA.NodeID, true, nil)
	lsA.ResetRequests()

	code, body, err = client.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId":   startOut.CascadeID,
		"message":     "blocked",
		"attachments": []map[string]any{{"id": att.ID}},
	}, nil)
	if err != nil || code != http.StatusForbidden {
		t.Fatalf("expected 403 on ReadOnly btw/reply, got code=%d err=%v body=%s", code, err, string(body))
	}
	if st, sErr := os.Stat(att.Path); sErr != nil || !st.ModTime().Equal(past) {
		t.Fatalf("expected no attachment replication when ReadOnly blocks btw/reply (ModTime want=%v got=%v)", past, st.ModTime())
	}
	m3AssertNoLSRequests(t, lsA, "ReadOnly NodeA btw/reply", "SendUserCascadeMessage")
}

func TestTier2_F14_BtwListEmptyItemsDoesNotPanicOrCorruptCascadeIndex(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F14-T2-Hub5",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "f14-t2-empty"})
	lsA.AddCascade("f14-empty-list-p", "Empty List Parent", "", nil)
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-EmptyList", MockLS: lsA})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB-EmptyList"})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F14T2Phone5", "ios", false)
	m3WarmCascadeIndex(t, client)

	// Missing cascadeId -> 400.
	if code, _, err := client.DoJSON(http.MethodGet, "/gateway/btw/list", nil, nil); err != nil || code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing cascadeId on btw/list, got code=%d err=%v", code, err)
	}

	// Mark NodeA ReadOnly -> btw/list is read-only and returns 200 {"items":[]}.
	SetNodePolicy(t, hubStack, nodeA.NodeID, true, nil)
	var listResp struct {
		Items []any `json:"items"`
	}
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/btw/list?cascadeId=f14-empty-list-p", nil, &listResp)
	if err != nil || code != http.StatusOK || len(listResp.Items) != 0 {
		t.Fatalf("expected 200 empty items on ReadOnly btw/list, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F14_BtwListBackfillPersistsAcrossHubRestartViaHubRoutesJSON(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F14-T2-Hub6",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	nodeAEnv := NewNodeEnv(t)
	lsA := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeAEnv.WorkspaceRoot, NodeTag: "f14-per-a"})
	lsA.AddCascade("f14-persist-p", "Persist Parent", "", nil)
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-Persist", Env: nodeAEnv, MockLS: lsA})

	nodeBEnv := NewNodeEnv(t)
	lsB := NewMockLanguageServer(t, MockLSOptions{WorkspaceDir: nodeBEnv.WorkspaceRoot, NodeTag: "f14-per-b"})
	nodeB := StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB-Persist", Env: nodeBEnv, MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F14T2Phone6", "ios", false)
	m3WarmCascadeIndex(t, client)

	lsA.AddCascade("f14-persist-s1", "Persist Side 1", "", map[string]any{
		"trajectoryMetadata": map[string]any{
			"workspaceUris":        []string{"file://" + filepath.ToSlash(lsA.WorkspaceDir)},
			"parentConversationId": "f14-persist-p",
		},
	})
	code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/UpdateConversationAnnotations",
		map[string]any{
			"cascadeId":        "f14-persist-p",
			"mergeAnnotations": true,
			"annotations":      map[string]any{"sideQuestionCascadeIds": []string{"f14-persist-s1"}},
		},
		nil,
	)
	if err != nil || code != http.StatusOK {
		t.Fatalf("UpdateConversationAnnotations failed: code=%d err=%v body=%s", code, err, string(body))
	}
	time.Sleep(1100 * time.Millisecond)

	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/btw/list?cascadeId=f14-persist-p", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/btw/list failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// Stop nodes cleanly before restarting Hub on the same DataDir, then inspect hub_routes.json.
	nodeA.Stack.Stop()
	nodeB.Stack.Stop()
	restarted := RestartHubStack(t, hubStack, GatewayStackOptions{
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	rawRoutes, err := os.ReadFile(filepath.Join(hubEnv.DataDir, "hub_routes.json"))
	if err != nil {
		t.Fatalf("read hub_routes.json: %v", err)
	}
	var persisted struct {
		Cascades map[string]string `json:"cascades"`
	}
	if err := json.Unmarshal(rawRoutes, &persisted); err != nil || persisted.Cascades["f14-persist-s1"] != nodeA.NodeID {
		t.Fatalf("expected f14-persist-s1 -> %s persisted in hub_routes.json, got %s", nodeA.NodeID, string(rawRoutes))
	}

	// Reconnect nodes onto restarted Hub; btw/reply for f14-persist-s1 must hit NodeA directly without probing NodeB.
	_ = StartLANNode(t, restarted, NodeStackOptions{Name: "NodeA-Persist", Env: nodeAEnv, MockLS: lsA})
	_ = StartLANNode(t, restarted, NodeStackOptions{Name: "NodeB-Persist", Env: nodeBEnv, MockLS: lsB})
	lsB.ResetRequests()
	rc := restarted.NewClient()
	rc.Token = client.Token
	rc.DeviceID = client.DeviceID

	code, body, err = rc.DoJSON(http.MethodPost, "/gateway/btw/reply", map[string]any{
		"cascadeId": "f14-persist-s1",
		"message":   "after restart",
	}, nil)
	if err != nil || code != http.StatusOK {
		t.Fatalf("POST /gateway/btw/reply after restart failed: code=%d err=%v body=%s", code, err, string(body))
	}
	m3AssertNoLSRequests(t, lsB, "NodeB after restart", "GetAllCascadeTrajectories", "GetCascadeTrajectory", "SendUserCascadeMessage")
}

// =========================================================================
// Feature F15 (Tier 2): /gateway/slash-commands Boundary Cases
// =========================================================================

func TestTier2_F15_OfflineFocusedNodeFallsBackGracefullyWithout502(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:           hubEnv,
		Name:          "F15-T2-Hub1",
		Headless:      true,
		ProbeTimeout:  300 * time.Millisecond,
		ListTimeout:   600 * time.Millisecond,
		ProbeInterval: 100 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "off-a"})
	lsA.SlashCommands = []map[string]any{{"info": map[string]any{"name": "skill-a", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill A"}}
	lsA.AddCascade("f15-off-a", "Off A", "", nil)
	nodeA := StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-Off", MockLS: lsA})

	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "off-b"})
	lsB.SlashCommands = []map[string]any{{"info": map[string]any{"name": "skill-b", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill B"}}
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB-On", MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F15T2Phone1", "ios", false)
	m3WarmCascadeIndex(t, client)

	// Focus on NodeA, verify NodeA's focused slash commands pre-stop, then stop NodeA and wait for offline transition.
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId=f15-off-a", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("focus NodeA failed: code=%d err=%v body=%s", code, err, string(body))
	}
	var preResp proxy.SlashCommandsResponse
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &preResp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("pre-stop GET /gateway/slash-commands failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if _, ok := m3HasSlashCommandNamed(preResp.Commands, "skill-a"); !ok {
		t.Fatalf("expected skill-a while focused on online NodeA, got %+v", preResp.Commands)
	}
	if _, ok := m3HasSlashCommandNamed(preResp.Commands, "skill-b"); ok {
		t.Fatalf("did not expect skill-b while focused on online NodeA, got %+v", preResp.Commands)
	}

	nodeA.Stack.Stop()
	if !m3PollCondition(3*time.Second, 50*time.Millisecond, func() bool {
		st := hubStack.Hub.BuildStatusResponse(false)
		for _, n := range st.Nodes {
			if n.ID == nodeA.NodeID {
				return !n.Online
			}
		}
		return false
	}) {
		t.Fatalf("timed out waiting for NodeA to transition offline")
	}

	var resp proxy.SlashCommandsResponse
	code, body, err = client.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &resp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected graceful 200 fallback when focused NodeA offline & NodeB online, got code=%d err=%v body=%s", code, err, string(body))
	}
	if _, ok := m3HasSlashCommandNamed(resp.Commands, "skill-b"); !ok {
		t.Fatalf("expected skill-b from online NodeB fallback, got %+v", resp.Commands)
	}
	if _, ok := m3HasSlashCommandNamed(resp.Commands, "skill-a"); ok {
		t.Fatalf("did not expect offline NodeA skill-a after fallback, got %+v", resp.Commands)
	}
}

func TestTier2_F15_SlashCommandsInvalidCascadeIdFailClosed(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F15-T2-Hub2",
		Headless:     true,
		ProbeTimeout: 400 * time.Millisecond,
		ListTimeout:  800 * time.Millisecond,
	})
	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "inv-a"})
	lsA.SlashCommands = []map[string]any{{"info": map[string]any{"name": "skill-a", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill A"}}
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-Inv", MockLS: lsA})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F15T2Phone2", "ios", false)

	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/slash-commands?cascadeId=nonexistent-cid-999", nil, nil); err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 fail-closed on GET /gateway/slash-commands?cascadeId=nonexistent-cid-999, got code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/slash-commands", map[string]any{"cascadeId": "nonexistent-cid-999"}, nil); err != nil || (code != http.StatusNotFound && code != http.StatusServiceUnavailable) {
		t.Fatalf("expected 404/503 fail-closed on POST /gateway/slash-commands{cascadeId:nonexistent}, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F15_UnfocusedAggregationDeduplicatesIdenticalCommandsAcrossNodes(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F15-T2-Hub3",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "dedup-a"})
	lsA.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "plan", "type": "SLASH_COMMAND_TYPE_SYSTEM"}, "title": "Plan"},
		{"info": map[string]any{"name": "shared-skill", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Shared Skill"},
		{"info": map[string]any{"name": "alpha-only", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Alpha Only"},
	}
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Alpha", MockLS: lsA})

	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "dedup-b"})
	lsB.SlashCommands = []map[string]any{
		{"info": map[string]any{"name": "plan", "type": "SLASH_COMMAND_TYPE_SYSTEM"}, "title": "Plan"},
		{"info": map[string]any{"name": "shared-skill", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Shared Skill"},
		{"info": map[string]any{"name": "beta-only", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Beta Only"},
	}
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "Beta", MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F15T2Phone3", "ios", false)

	var resp proxy.SlashCommandsResponse
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/slash-commands?refresh=1", nil, &resp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("GET /gateway/slash-commands?refresh=1 failed: code=%d err=%v body=%s", code, err, string(body))
	}

	counts := map[string]int{}
	for _, c := range resp.Commands {
		counts[c.Name]++
	}
	for _, sysName := range []string{"plan", "workflow", "btw"} {
		if counts[sysName] != 1 {
			t.Fatalf("expected system command %q exactly once, got %d (%+v)", sysName, counts[sysName], resp.Commands)
		}
	}
	alphaCmd, okA := m3HasSlashCommandNamed(resp.Commands, "alpha-only")
	betaCmd, okB := m3HasSlashCommandNamed(resp.Commands, "beta-only")
	if !okA || !okB {
		t.Fatalf("expected both alpha-only and beta-only in aggregated response, got %+v", resp.Commands)
	}
	if !strings.Contains(alphaCmd.Title+alphaCmd.Description, "Alpha") || !strings.Contains(betaCmd.Title+betaCmd.Description, "Beta") {
		t.Fatalf("expected node labels on alpha-only (%+v) and beta-only (%+v)", alphaCmd, betaCmd)
	}
	if counts["shared-skill"] < 1 {
		t.Fatalf("expected shared-skill present in aggregated response, got %+v", resp.Commands)
	}
}

func TestTier2_F15_ReadOnlyDefaultHubAllowsSlashCommandsOnAllReadOnlyNodes(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	nodeAEnv := NewNodeEnv(t)
	roCreds, err := hub.LoadOrCreateNodeCredentials(nodeAEnv.DataDir, "AllRO-A")
	if err != nil {
		t.Fatalf("LoadOrCreateNodeCredentials: %v", err)
	}
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:             hubEnv,
		Name:            "F15-T2-Hub4",
		Headless:        true,
		ReadOnlyDefault: roCreds.NodeID,
		ProbeTimeout:    500 * time.Millisecond,
		ListTimeout:     1000 * time.Millisecond,
	})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "AllRO-A", Env: nodeAEnv, ReadOnly: true})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "AllRO-B", ReadOnly: true})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F15T2Phone4", "ios", false)

	var resp proxy.SlashCommandsResponse
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &resp); err != nil || code != http.StatusOK || len(resp.Commands) == 0 {
		t.Fatalf("GET /gateway/slash-commands on all-ReadOnly cluster failed: code=%d err=%v body=%s", code, err, string(body))
	}
	if code, body, err := client.DoJSON(http.MethodPost, "/gateway/slash-commands", map[string]any{}, &resp); err != nil || code != http.StatusOK || len(resp.Commands) == 0 {
		t.Fatalf("POST /gateway/slash-commands on all-ReadOnly cluster failed: code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F15_SlashCommandsUnauthenticatedRejected401AndUnknownNode404(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F15-T2-Hub5",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-Auth"})

	unauth := hubStack.NewClient()
	unauth.ForwardedHeaders["X-Forwarded-For"] = "203.0.113.9"
	if code, _, err := unauth.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, nil); err != nil || code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated proxied /gateway/slash-commands, got code=%d err=%v", code, err)
	}

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F15T2Phone5", "ios", false)
	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/slash-commands?node=missing-node-id", nil, nil); err != nil || code != http.StatusNotFound {
		t.Fatalf("expected 404 for ?node=missing-node-id, got code=%d err=%v body=%s", code, err, string(body))
	}
}

func TestTier2_F15_DeletingFocusedCascadeClearsOrSafeResetsDeviceFocus(t *testing.T) {
	hubEnv := NewIsolatedEnv(t)
	hubStack := StartHubStack(t, GatewayStackOptions{
		Env:          hubEnv,
		Name:         "F15-T2-Hub6",
		Headless:     true,
		ProbeTimeout: 500 * time.Millisecond,
		ListTimeout:  1000 * time.Millisecond,
	})

	lsA := NewMockLanguageServer(t, MockLSOptions{NodeTag: "del-a"})
	lsA.SlashCommands = []map[string]any{{"info": map[string]any{"name": "skill-a", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill A"}}
	lsA.AddCascade("f15-del-a", "Del A", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeA-Del", MockLS: lsA})

	lsB := NewMockLanguageServer(t, MockLSOptions{NodeTag: "del-b"})
	lsB.SlashCommands = []map[string]any{{"info": map[string]any{"name": "skill-b", "type": "SLASH_COMMAND_TYPE_SKILL"}, "title": "Skill B"}}
	lsB.AddCascade("f15-del-b", "Del B", "", nil)
	_ = StartLANNode(t, hubStack, NodeStackOptions{Name: "NodeB-Del", MockLS: lsB})

	client := hubStack.NewClient()
	client.PairViaSessionAndCode(t, hubEnv.AdminToken, "F15T2Phone6", "ios", false)
	m3WarmCascadeIndex(t, client)

	if code, body, err := client.DoJSON(http.MethodGet, "/gateway/cascade/messages?cascadeId=f15-del-a", nil, nil); err != nil || code != http.StatusOK {
		t.Fatalf("focus NodeA failed: code=%d err=%v body=%s", code, err, string(body))
	}

	if code, body, err := client.DoJSON(
		http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/DeleteCascadeTrajectory",
		map[string]any{"cascadeId": "f15-del-a"},
		nil,
	); err != nil || code != http.StatusOK {
		t.Fatalf("DeleteCascadeTrajectory(f15-del-a) failed: code=%d err=%v body=%s", code, err, string(body))
	}

	// Deleting focused cascade resets/clears device focus safely; unscoped /gateway/slash-commands must return 200 with aggregated skills.
	var resp proxy.SlashCommandsResponse
	code, body, err := client.DoJSON(http.MethodGet, "/gateway/slash-commands", nil, &resp)
	if err != nil || code != http.StatusOK {
		t.Fatalf("expected 200 after deleting focused cascade, got code=%d err=%v body=%s", code, err, string(body))
	}
	if _, ok := m3HasSlashCommandNamed(resp.Commands, "skill-b"); !ok {
		t.Fatalf("expected safe reset/aggregation including skill-b after deleting focused cascade, got %+v", resp.Commands)
	}
}
