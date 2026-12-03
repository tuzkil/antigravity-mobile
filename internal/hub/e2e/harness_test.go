package e2e_test

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"antigravity-mobile/internal/auth"
	"antigravity-mobile/internal/config"
	"antigravity-mobile/internal/e2ee"
	"antigravity-mobile/internal/hub"
	"antigravity-mobile/internal/inspector"
	"antigravity-mobile/internal/notifier"
	"antigravity-mobile/internal/proxy"
	"antigravity-mobile/web"

	"github.com/gorilla/websocket"
)

// TestMain isolates process-wide singletons (HOME, auth.saltOnce, inbox, antigravity data dir,
// pricing sync, discovery, APNs, CF tunnel) into a temporary directory outside /scratch/.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "mgy-e2e-root-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create TestMain temp root: %v\n", err)
		os.Exit(1)
	}
	if strings.Contains(strings.ToLower(root), "/scratch/") {
		_ = os.RemoveAll(root)
		fmt.Fprintf(os.Stderr, "temp root must not contain /scratch/: %s\n", root)
		os.Exit(1)
	}

	homeDir := filepath.Join(root, "home")
	dataDir := filepath.Join(root, "data")
	inboxDir := filepath.Join(root, "inbox")
	agDir := filepath.Join(root, "antigravity")
	wsDir := filepath.Join(root, "workspace")
	for _, d := range []string{homeDir, dataDir, inboxDir, agDir, wsDir} {
		if mkErr := os.MkdirAll(d, 0700); mkErr != nil {
			_ = os.RemoveAll(root)
			fmt.Fprintf(os.Stderr, "failed to create TestMain subdir %s: %v\n", d, mkErr)
			os.Exit(1)
		}
	}

	_ = os.Setenv("HOME", homeDir)
	_ = os.Setenv("MULTIGRAVITY_DATA_DIR", dataDir)
	_ = os.Setenv("MULTIGRAVITY_AUTH_STORE_PATH", filepath.Join(dataDir, "auth_store.json"))
	_ = os.Setenv("MULTIGRAVITY_PUSH_STORE_PATH", filepath.Join(dataDir, "push_devices.json"))
	_ = os.Setenv("MGY_INBOX_DIR", inboxDir)
	_ = os.Setenv("MGY_ANTIGRAVITY_DATA_DIR", agDir)
	_ = os.Setenv("MULTIGRAVITY_ALLOWED_WORKSPACE_ROOTS", wsDir)
	_ = os.Setenv("AUTH_SALT", "mgy-e2e-deterministic-salt-v1")
	_ = os.Setenv("MGY_DISABLE_PRICING_SYNC", "1")
	_ = os.Setenv("MGY_DISABLE_DISCOVERY", "1")
	_ = os.Setenv("APNS_ENABLED", "0")
	_ = os.Setenv("CF_TUNNEL_ENABLED", "0")

	code := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(code)
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// IsolatedEnv holds per-test isolated directories and environment variables.
type IsolatedEnv struct {
	Root               string
	Home               string
	DataDir            string
	AuthStorePath      string
	PushStorePath      string
	InboxDir           string
	AntigravityDataDir string
	WorkspaceRoot      string
	AdminToken         string
}

// NewIsolatedEnv creates an isolated per-test directory tree via t.TempDir() (verified not under /scratch/)
// and binds all Gateway/Auth/Proxy/Notifier path env vars via t.Setenv.
func NewIsolatedEnv(t *testing.T) *IsolatedEnv {
	t.Helper()
	root := t.TempDir()
	if strings.Contains(strings.ToLower(root), "/scratch/") {
		t.Fatalf("t.TempDir() must not contain /scratch/, got %q", root)
	}

	env := &IsolatedEnv{
		Root:               root,
		Home:               filepath.Join(root, "home"),
		DataDir:            filepath.Join(root, "data"),
		InboxDir:           filepath.Join(root, "inbox"),
		AntigravityDataDir: filepath.Join(root, "antigravity"),
		WorkspaceRoot:      filepath.Join(root, "workspace"),
		AdminToken:         "e2e-admin-" + randomHex(8),
	}
	env.AuthStorePath = filepath.Join(env.DataDir, "auth_store.json")
	env.PushStorePath = filepath.Join(env.DataDir, "push_devices.json")

	for _, d := range []string{env.Home, env.DataDir, env.InboxDir, env.AntigravityDataDir, env.WorkspaceRoot} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	t.Setenv("HOME", env.Home)
	t.Setenv("MULTIGRAVITY_DATA_DIR", env.DataDir)
	t.Setenv("MULTIGRAVITY_AUTH_STORE_PATH", env.AuthStorePath)
	t.Setenv("MULTIGRAVITY_PUSH_STORE_PATH", env.PushStorePath)
	t.Setenv("MULTIGRAVITY_ADMIN_TOKEN", env.AdminToken)
	t.Setenv("MGY_INBOX_DIR", env.InboxDir)
	t.Setenv("MGY_ANTIGRAVITY_DATA_DIR", env.AntigravityDataDir)
	t.Setenv("MULTIGRAVITY_ALLOWED_WORKSPACE_ROOTS", env.WorkspaceRoot)
	t.Setenv("MGY_DISABLE_DISCOVERY", "1")
	t.Setenv("MGY_DISABLE_PRICING_SYNC", "1")
	t.Setenv("APNS_ENABLED", "0")
	t.Setenv("CF_TUNNEL_ENABLED", "0")
	t.Setenv("CACHE_MISS_AUDIT_STATE_PATH", filepath.Join(env.DataDir, "cache_miss_state.json"))
	t.Setenv("CACHE_MISS_AUDIT_REPORT_PATH", filepath.Join(env.DataDir, "cache_miss_report.md"))

	return env
}

// NewNodeEnv creates an isolated per-node directory tree via t.TempDir() without overwriting
// process-wide t.Setenv values (such as MULTIGRAVITY_ADMIN_TOKEN or MULTIGRAVITY_DATA_DIR) set
// by the Hub's NewIsolatedEnv, while registering its WorkspaceRoot in MULTIGRAVITY_ALLOWED_WORKSPACE_ROOTS.
func NewNodeEnv(t *testing.T) *IsolatedEnv {
	t.Helper()
	root := t.TempDir()
	if strings.Contains(strings.ToLower(root), "/scratch/") {
		t.Fatalf("t.TempDir() must not contain /scratch/, got %q", root)
	}
	env := &IsolatedEnv{
		Root:               root,
		Home:               filepath.Join(root, "home"),
		DataDir:            filepath.Join(root, "data"),
		InboxDir:           filepath.Join(root, "inbox"),
		AntigravityDataDir: filepath.Join(root, "antigravity"),
		WorkspaceRoot:      filepath.Join(root, "workspace"),
		AdminToken:         os.Getenv("MULTIGRAVITY_ADMIN_TOKEN"),
	}
	env.AuthStorePath = filepath.Join(env.DataDir, "auth_store.json")
	env.PushStorePath = filepath.Join(env.DataDir, "push_devices.json")
	for _, d := range []string{env.Home, env.DataDir, env.InboxDir, env.AntigravityDataDir, env.WorkspaceRoot} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if curRoots := os.Getenv("MULTIGRAVITY_ALLOWED_WORKSPACE_ROOTS"); curRoots != "" {
		t.Setenv("MULTIGRAVITY_ALLOWED_WORKSPACE_ROOTS", curRoots+string(os.PathListSeparator)+env.WorkspaceRoot)
	}
	return env
}

// =========================================================================
// MockUpstreamDiscoverer
// =========================================================================

// MockUpstreamDiscoverer implements inspector.UpstreamDiscoverer, ForceScanner,
// BackoffResetter, and FailureReasonReporter without spawning subprocesses.
type MockUpstreamDiscoverer struct {
	mu      sync.RWMutex
	cur     *inspector.InstanceInfo
	reason  string
	updates []func(inspector.InstanceInfo)
}

var (
	_ inspector.UpstreamDiscoverer    = (*MockUpstreamDiscoverer)(nil)
	_ inspector.ForceScanner          = (*MockUpstreamDiscoverer)(nil)
	_ inspector.BackoffResetter       = (*MockUpstreamDiscoverer)(nil)
	_ inspector.FailureReasonReporter = (*MockUpstreamDiscoverer)(nil)
)

// NewMockUpstreamDiscoverer creates a deterministic in-memory discoverer.
func NewMockUpstreamDiscoverer(info *inspector.InstanceInfo) *MockUpstreamDiscoverer {
	var cp *inspector.InstanceInfo
	if info != nil {
		v := *info
		cp = &v
	}
	return &MockUpstreamDiscoverer{cur: cp}
}

func (d *MockUpstreamDiscoverer) Current() *inspector.InstanceInfo {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.cur == nil {
		return nil
	}
	v := *d.cur
	return &v
}

func (d *MockUpstreamDiscoverer) Scan() *inspector.InstanceInfo {
	return d.Current()
}

func (d *MockUpstreamDiscoverer) ForceScan() *inspector.InstanceInfo {
	return d.Current()
}

func (d *MockUpstreamDiscoverer) ResetBackoff() {}

func (d *MockUpstreamDiscoverer) LastFailureReason() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.reason
}

func (d *MockUpstreamDiscoverer) Start() {}
func (d *MockUpstreamDiscoverer) Stop()  {}

func (d *MockUpstreamDiscoverer) OnUpdate(fn func(inspector.InstanceInfo)) {
	if fn == nil {
		return
	}
	d.mu.Lock()
	d.updates = append(d.updates, fn)
	d.mu.Unlock()
}

// SetInstance replaces the active instance snapshot and notifies registered callbacks.
func (d *MockUpstreamDiscoverer) SetInstance(info *inspector.InstanceInfo) {
	d.mu.Lock()
	if info == nil {
		d.cur = nil
		d.reason = inspector.ReasonAntigravityNotRunning
	} else {
		v := *info
		d.cur = &v
		if !v.IsHealthy {
			d.reason = inspector.ReasonLSNotReady
		} else {
			d.reason = inspector.ReasonNone
		}
	}
	cbs := append([]func(inspector.InstanceInfo){}, d.updates...)
	d.mu.Unlock()

	if info != nil {
		for _, cb := range cbs {
			cb(*info)
		}
	}
}

// =========================================================================
// MockLanguageServer
// =========================================================================

// RecordedLSRequest captures an inbound HTTP/WS request received by MockLanguageServer.
type RecordedLSRequest struct {
	Method     string
	Path       string
	Query      string
	Headers    http.Header
	Body       []byte
	ReceivedAt time.Time
}

// MockLSOptions configures a MockLanguageServer instance.
type MockLSOptions struct {
	CSRFToken    string
	WorkspaceDir string
	NodeTag      string
}

// MockLanguageServer simulates an Antigravity language_server over TLS + HTTP/2 + WS.
type MockLanguageServer struct {
	Server          *httptest.Server
	SidecarUIServer *httptest.Server
	Port            int
	CSRFToken       string
	WorkspaceDir    string
	Discoverer      *MockUpstreamDiscoverer

	nodeTag string

	mu                sync.RWMutex
	Trajectories      map[string]map[string]any
	TrajectoryDetails map[string]map[string]any
	Steps             map[string][]map[string]any
	SlashCommands     []map[string]any
	Models            map[string]any
	Permissions       map[string]any
	ArtifactSnapshots map[string][]map[string]any
	Terminals         []map[string]any
	Sidecars          []map[string]any
	Projects          []map[string]any
	Rules             []map[string]any
	BackgroundTasks   []map[string]any
	UpdateStatus      map[string]any
	ChangelogPath     string
	UserEmail         string
	UserName          string
	NextCascadeSeq    int
	NextTerminalSeq   int
	delays            map[string]time.Duration
	handlers          map[string]http.HandlerFunc
	requests          []RecordedLSRequest
	shutdownCh        chan struct{}
	shutdownOnce      sync.Once
}

// NewMockLanguageServer starts an HTTPS (HTTP/2 + HTTP/1.1 WS fallback) MockLanguageServer
// plus a local SidecarUIServer, wired into t.Cleanup.
func NewMockLanguageServer(t *testing.T, opts ...MockLSOptions) *MockLanguageServer {
	t.Helper()
	var cfg MockLSOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	if cfg.CSRFToken == "" {
		cfg.CSRFToken = "csrf-" + randomHex(8)
	}
	if cfg.NodeTag == "" {
		cfg.NodeTag = "ls-" + randomHex(3)
	}
	if cfg.WorkspaceDir == "" {
		cfg.WorkspaceDir = t.TempDir()
	}
	if strings.Contains(strings.ToLower(cfg.WorkspaceDir), "/scratch/") {
		t.Fatalf("MockLS WorkspaceDir must not contain /scratch/: %s", cfg.WorkspaceDir)
	}

	sidecarSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     true,
			"path":   r.URL.Path,
			"query":  r.URL.RawQuery,
			"origin": r.Header.Get("Origin"),
		})
	}))
	sidecarPort := sidecarSrv.Listener.Addr().(*net.TCPAddr).Port

	changelogFile := filepath.Join(cfg.WorkspaceDir, "CHANGELOG.md")
	_ = os.WriteFile(changelogFile, []byte("# Antigravity 2.38.0\n- Mock changelog\n"), 0600)

	wsURI := "file://" + filepath.ToSlash(cfg.WorkspaceDir)

	m := &MockLanguageServer{
		SidecarUIServer:   sidecarSrv,
		CSRFToken:         cfg.CSRFToken,
		WorkspaceDir:      cfg.WorkspaceDir,
		nodeTag:           cfg.NodeTag,
		Trajectories:      make(map[string]map[string]any),
		TrajectoryDetails: make(map[string]map[string]any),
		Steps:             make(map[string][]map[string]any),
		ArtifactSnapshots: make(map[string][]map[string]any),
		UserEmail:         "test@example.com",
		UserName:          "Test User",
		ChangelogPath:     changelogFile,
		delays:            make(map[string]time.Duration),
		handlers:          make(map[string]http.HandlerFunc),
		shutdownCh:        make(chan struct{}),
		SlashCommands: []map[string]any{
			{
				"info": map[string]any{
					"name":            "plan",
					"type":            "SLASH_COMMAND_TYPE_SYSTEM",
					"icon":            "ballot",
					"modelFacingText": "Plan mode",
				},
				"title":       "Plan",
				"description": "Create plan",
			},
			{
				"info": map[string]any{
					"name":            "my-skill-" + cfg.NodeTag,
					"type":            "SLASH_COMMAND_TYPE_SKILL",
					"icon":            "code_blocks",
					"definitionPath":  filepath.Join(cfg.WorkspaceDir, ".agents/skills/my-skill/SKILL.md"),
					"modelFacingText": "Skill prompt",
				},
				"title":       "Skill " + cfg.NodeTag,
				"description": "Custom skill on " + cfg.NodeTag,
			},
		},
		Models: map[string]any{
			"response": map[string]any{
				"models": map[string]any{
					"MODEL_PLACEHOLDER_M318": map[string]any{
						"model":        "MODEL_PLACEHOLDER_M318",
						"displayName":  "Gemini 3.8 Flash (High)",
						"recommended":  true,
						"modelOrAlias": map[string]any{"model": "MODEL_PLACEHOLDER_M318"},
					},
				},
				"defaultAgentModelId": "MODEL_PLACEHOLDER_M318",
				"agentModelSorts": []map[string]any{
					{
						"displayName": "Recommended",
						"groups":      []map[string]any{{"modelIds": []string{"MODEL_PLACEHOLDER_M318"}}},
					},
				},
			},
		},
		Permissions: map[string]any{
			"globalPreset": "AGENT_PERMISSION_PRESET_DEFAULT",
			"settings": map[string]any{
				"permissionPreset":             "AGENT_PERMISSION_PRESET_DEFAULT",
				"autoExecutionPolicy":          "EAGER",
				"nonWorkspaceFileAccessPolicy": "WORKSPACE_ONLY",
				"enableTerminalSandbox":        true,
			},
		},
		Terminals: []map[string]any{
			{
				"terminalId": "term-" + cfg.NodeTag + "-1",
				"title":      "zsh",
				"cwd":        cfg.WorkspaceDir,
			},
		},
		Sidecars: []map[string]any{
			{
				"sidecarId": "schedule-" + cfg.NodeTag + "-1",
				"status":    "RUNNING",
				"builtin":   "schedule",
				"config": map[string]any{
					"builtin":     "schedule",
					"displayName": "Job " + cfg.NodeTag,
					"args":        []string{"--cron", "0 * * * *", "--prompt", "hi"},
				},
				"webPort": sidecarPort,
				"baseUrl": sidecarSrv.URL,
				"userConfig": map[string]any{
					"enabled": true,
				},
			},
		},
		Projects: []map[string]any{
			{
				"id":   "prj-" + cfg.NodeTag + "-1",
				"name": filepath.Base(cfg.WorkspaceDir),
				"projectResources": map[string]any{
					"resources": []map[string]any{
						{"folderUri": wsURI},
					},
				},
			},
		},
		UpdateStatus: map[string]any{
			"currentVersion":  "2.37.0",
			"latestVersion":   "2.38.0",
			"updateAvailable": true,
		},
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(m.serveHTTP))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	m.Server = srv
	m.Port = srv.Listener.Addr().(*net.TCPAddr).Port
	m.Discoverer = NewMockUpstreamDiscoverer(&inspector.InstanceInfo{
		PID:          os.Getpid(),
		Port:         m.Port,
		CSRFToken:    m.CSRFToken,
		DiscoveredAt: time.Now(),
		IsHealthy:    true,
		Version:      "2.37.0",
	})

	t.Cleanup(m.Close)
	return m
}

// Close immediately unblocks any active HTTP/2 streams, WebSocket loops, or delayed RPCs
// and shuts down both MockLanguageServer and SidecarUIServer without StateActive hangs.
func (m *MockLanguageServer) Close() {
	if m == nil {
		return
	}
	m.shutdownOnce.Do(func() {
		if m.shutdownCh != nil {
			close(m.shutdownCh)
		}
		if m.Server != nil {
			if m.Server.Config != nil {
				_ = m.Server.Config.Close()
			}
			m.Server.Close()
		}
		if m.SidecarUIServer != nil {
			if m.SidecarUIServer.Config != nil {
				_ = m.SidecarUIServer.Config.Close()
			}
			m.SidecarUIServer.Close()
		}
	})
}

// Requests returns a copy of all recorded requests.
func (m *MockLanguageServer) Requests() []RecordedLSRequest {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]RecordedLSRequest, len(m.requests))
	for i, req := range m.requests {
		cp := req
		cp.Headers = req.Headers.Clone()
		cp.Body = append([]byte(nil), req.Body...)
		out[i] = cp
	}
	return out
}

// RequestsFor returns recorded requests whose Path contains substr.
func (m *MockLanguageServer) RequestsFor(substr string) []RecordedLSRequest {
	all := m.Requests()
	var out []RecordedLSRequest
	for _, r := range all {
		if strings.Contains(r.Path, substr) {
			out = append(out, r)
		}
	}
	return out
}

// ResetRequests clears recorded request history.
func (m *MockLanguageServer) ResetRequests() {
	m.mu.Lock()
	m.requests = nil
	m.mu.Unlock()
}

// SetDelay configures artificial latency for requests whose path contains pattern (or "" for global).
func (m *MockLanguageServer) SetDelay(pattern string, d time.Duration) {
	m.mu.Lock()
	if d <= 0 {
		delete(m.delays, pattern)
	} else {
		m.delays[pattern] = d
	}
	m.mu.Unlock()
}

// SetHandler registers a custom override handler for a URL path suffix.
func (m *MockLanguageServer) SetHandler(pathSuffix string, fn http.HandlerFunc) {
	m.mu.Lock()
	if fn == nil {
		delete(m.handlers, pathSuffix)
	} else {
		m.handlers[pathSuffix] = fn
	}
	m.mu.Unlock()
}

// SetHealthy toggles the discoverer's IsHealthy flag.
func (m *MockLanguageServer) SetHealthy(healthy bool) {
	m.Discoverer.SetInstance(&inspector.InstanceInfo{
		PID:          os.Getpid(),
		Port:         m.Port,
		CSRFToken:    m.CSRFToken,
		DiscoveredAt: time.Now(),
		IsHealthy:    healthy,
		Version:      "2.37.0",
	})
}

// AddCascade seeds a trajectory summary and detailed trajectory + default steps.
func (m *MockLanguageServer) AddCascade(cascadeID, title, workspacePath string, extra map[string]any) {
	if workspacePath == "" {
		workspacePath = m.WorkspaceDir
	}
	wsURI := workspacePath
	if !strings.HasPrefix(wsURI, "file://") {
		wsURI = "file://" + filepath.ToSlash(wsURI)
	}
	if title == "" {
		title = "Session " + cascadeID
	}

	summary := map[string]any{
		"summary":          title,
		"status":           "CASCADE_RUN_STATUS_IDLE",
		"stepCount":        2,
		"lastModifiedTime": time.Now().UTC().Format(time.RFC3339),
		"annotations": map[string]any{
			"title":    title,
			"archived": false,
			"starred":  false,
		},
		"trajectoryMetadata": map[string]any{
			"workspaceUris":        []string{wsURI},
			"projectId":            "prj-" + m.nodeTag + "-1",
			"parentConversationId": "",
		},
	}
	for k, v := range extra {
		summary[k] = v
	}

	steps := []map[string]any{
		{
			"type":   "CORTEX_STEP_TYPE_USER_INPUT",
			"status": "CORTEX_STEP_STATUS_DONE",
			"userInput": map[string]any{
				"items": []map[string]any{{"text": "Hello from " + cascadeID}},
			},
		},
		{
			"type":   "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
			"status": "CORTEX_STEP_STATUS_DONE",
			"plannerResponse": map[string]any{
				"response": "Ack from " + m.nodeTag,
			},
		},
	}

	detail := map[string]any{
		"trajectory": map[string]any{
			"trajectoryId":  cascadeID,
			"cascadeId":     cascadeID,
			"workspaceUris": []string{wsURI},
			"summary":       title,
			"annotations":   map[string]any{"title": title},
			"steps":         steps,
			"executorMetadatas": []map[string]any{
				{"cascadeConfig": map[string]any{"plannerConfig": map[string]any{"planModel": "MODEL_PLACEHOLDER_M318"}}},
			},
		},
		"status":               "CASCADE_RUN_STATUS_IDLE",
		"numTotalSteps":        len(steps),
		"pendingAgentMessages": []any{},
	}

	m.mu.Lock()
	m.Trajectories[cascadeID] = summary
	m.TrajectoryDetails[cascadeID] = detail
	m.Steps[cascadeID] = steps
	m.mu.Unlock()
}

// AddSubagent seeds a running subagent into both Trajectories (with trajectoryMetadata.parentConversationId)
// and TrajectoryDetails so /gateway/subagent/stop succeeds with 200.
func (m *MockLanguageServer) AddSubagent(cascadeID, parentCascadeID, title, workspacePath string) {
	if workspacePath == "" {
		workspacePath = m.WorkspaceDir
	}
	wsURI := workspacePath
	if !strings.HasPrefix(wsURI, "file://") {
		wsURI = "file://" + filepath.ToSlash(wsURI)
	}
	if title == "" {
		title = "Subagent " + cascadeID
	}
	summary := map[string]any{
		"summary":          title,
		"status":           "CASCADE_RUN_STATUS_RUNNING",
		"stepCount":        1,
		"lastModifiedTime": time.Now().UTC().Format(time.RFC3339),
		"annotations": map[string]any{
			"title":    title,
			"archived": false,
			"starred":  false,
		},
		"trajectoryMetadata": map[string]any{
			"workspaceUris":        []string{wsURI},
			"projectId":            "prj-" + m.nodeTag + "-1",
			"parentConversationId": parentCascadeID,
		},
	}
	detail := map[string]any{
		"trajectory": map[string]any{
			"trajectoryId":         cascadeID,
			"cascadeId":            cascadeID,
			"parentConversationId": parentCascadeID,
			"workspaceUris":        []string{wsURI},
			"summary":              title,
			"steps":                []map[string]any{},
			"metadata": map[string]any{
				"parentConversationId": parentCascadeID,
			},
		},
		"status":               "CASCADE_RUN_STATUS_RUNNING",
		"numTotalSteps":        0,
		"pendingAgentMessages": []any{},
	}
	m.mu.Lock()
	m.Trajectories[cascadeID] = summary
	m.TrajectoryDetails[cascadeID] = detail
	m.Steps[cascadeID] = []map[string]any{}
	m.mu.Unlock()
}

// AddHiddenSubagent seeds a hidden subagent (TrajectoryDetails only, omitted from Trajectories summaries)
// for testing probeHiddenCascadeNode via GetCascadeTrajectory.
func (m *MockLanguageServer) AddHiddenSubagent(cascadeID, parentCascadeID, title, workspacePath string) {
	if workspacePath == "" {
		workspacePath = m.WorkspaceDir
	}
	wsURI := workspacePath
	if !strings.HasPrefix(wsURI, "file://") {
		wsURI = "file://" + filepath.ToSlash(wsURI)
	}
	if title == "" {
		title = "Hidden Subagent " + cascadeID
	}
	detail := map[string]any{
		"trajectory": map[string]any{
			"trajectoryId":         cascadeID,
			"cascadeId":            cascadeID,
			"parentConversationId": parentCascadeID,
			"workspaceUris":        []string{wsURI},
			"summary":              title,
			"steps":                []map[string]any{},
			"metadata": map[string]any{
				"parentConversationId": parentCascadeID,
			},
		},
		"status":               "CASCADE_RUN_STATUS_RUNNING",
		"numTotalSteps":        0,
		"pendingAgentMessages": []any{},
	}
	m.mu.Lock()
	m.TrajectoryDetails[cascadeID] = detail
	m.Steps[cascadeID] = []map[string]any{}
	m.mu.Unlock()
}

func (m *MockLanguageServer) lookupDelay(path string) time.Duration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if d, ok := m.delays[path]; ok && d > 0 {
		return d
	}
	for pat, d := range m.delays {
		if pat != "" && strings.Contains(path, pat) && d > 0 {
			return d
		}
	}
	return m.delays[""]
}

func (m *MockLanguageServer) lookupHandler(path string) http.HandlerFunc {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for suffix, fn := range m.handlers {
		if strings.HasSuffix(path, suffix) {
			return fn
		}
	}
	return nil
}

func (m *MockLanguageServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	isWS := strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
	var bodyBytes []byte
	if !isWS && r.Body != nil {
		bodyBytes, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}

	m.mu.Lock()
	m.requests = append(m.requests, RecordedLSRequest{
		Method:     r.Method,
		Path:       r.URL.Path,
		Query:      r.URL.RawQuery,
		Headers:    r.Header.Clone(),
		Body:       bodyBytes,
		ReceivedAt: time.Now(),
	})
	m.mu.Unlock()

	if m.CSRFToken != "" && r.Header.Get("x-codeium-csrf-token") != m.CSRFToken {
		http.Error(w, `{"error":"invalid csrf token"}`, http.StatusForbidden)
		return
	}

	if d := m.lookupDelay(r.URL.Path); d > 0 {
		timer := time.NewTimer(d)
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-m.shutdownCh:
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	if custom := m.lookupHandler(r.URL.Path); custom != nil {
		custom(w, r)
		return
	}

	switch r.URL.Path {
	case "/connect-websocket":
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		wsDone := make(chan struct{})
		defer close(wsDone)
		go func() {
			select {
			case <-m.shutdownCh:
				_ = conn.Close()
			case <-wsDone:
			}
		}()
		for {
			mt, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(mt, msg); err != nil {
				return
			}
		}

	case "/voice/ws":
		upgrader := websocket.Upgrader{
			CheckOrigin:  func(*http.Request) bool { return true },
			Subprotocols: []string{"jetski-voice-proto"},
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		wsDone := make(chan struct{})
		defer close(wsDone)
		go func() {
			select {
			case <-m.shutdownCh:
				_ = conn.Close()
			case <-wsDone:
			}
		}()
		for {
			mt, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(mt, msg); err != nil {
				return
			}
		}
	}

	// Parse ConnectRPC body (handling optional 5-byte Connect streaming envelope).
	var reqMap map[string]any
	if len(bodyBytes) > 0 {
		raw := bodyBytes
		if len(raw) >= 5 && (raw[0] == 0x00 || raw[0] == 0x02) && !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
			frameLen := int(binary.BigEndian.Uint32(raw[1:5]))
			if 5+frameLen <= len(raw) {
				raw = raw[5 : 5+frameLen]
			}
		}
		_ = json.Unmarshal(raw, &reqMap)
	}

	method := pathSuffixMethod(r.URL.Path)
	switch method {
	case "GetStatus":
		writeJSONResp(w, http.StatusOK, map[string]any{"status": "OK"})
	case "GetUserStatus":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			return http.StatusOK, map[string]any{
				"userStatus": map[string]any{"name": m.UserName, "email": m.UserEmail},
			}
		})
	case "GetAuthStatus":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			return http.StatusOK, map[string]any{"authenticated": true, "email": m.UserEmail}
		})
	case "GetCascadeNuxes":
		writeJSONResp(w, http.StatusOK, map[string]any{"nuxes": []any{}})
	case "GetAvailableModels":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			return http.StatusOK, m.Models
		})
	case "GetMendelFlags":
		writeJSONResp(w, http.StatusOK, map[string]any{})
	case "GetSlashCommands":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			return http.StatusOK, map[string]any{"commands": m.SlashCommands}
		})
	case "GetAllCascadeTrajectories":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			return http.StatusOK, map[string]any{"trajectorySummaries": m.Trajectories}
		})
	case "GetCascadeTrajectory":
		cid, _ := reqMap["cascadeId"].(string)
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			det, ok := m.TrajectoryDetails[cid]
			if !ok {
				return http.StatusNotFound, map[string]any{"code": "not_found", "message": "cascade not found"}
			}
			return http.StatusOK, det
		})
	case "GetCascadeTrajectorySteps":
		cid, _ := reqMap["cascadeId"].(string)
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			steps, ok := m.Steps[cid]
			if !ok {
				return http.StatusOK, map[string]any{"steps": []any{}}
			}
			return http.StatusOK, map[string]any{"steps": steps}
		})
	case "GetCascadeTrajectoryGeneratorMetadata":
		writeJSONResp(w, http.StatusOK, map[string]any{"generatorMetadata": []any{}})
	case "StartCascade":
		m.mu.Lock()
		m.NextCascadeSeq++
		cid := fmt.Sprintf("cid-%s-%d", m.nodeTag, m.NextCascadeSeq)
		m.mu.Unlock()
		ws := m.WorkspaceDir
		if uris, ok := reqMap["workspaceUris"].([]any); ok && len(uris) > 0 {
			if s, ok := uris[0].(string); ok && s != "" {
				ws = s
			}
		}
		wsURI := ws
		if !strings.HasPrefix(wsURI, "file://") {
			wsURI = "file://" + filepath.ToSlash(wsURI)
		}
		tType, _ := reqMap["trajectoryType"].(string)
		extra := map[string]any{}
		if tType == "CORTEX_TRAJECTORY_TYPE_SIDE_QUESTION" {
			extra["trajectoryType"] = tType
			var parentID string
			if base, ok := reqMap["baseTrajectoryIdentifier"].(map[string]any); ok {
				parentID, _ = base["cascadeId"].(string)
				if parentID == "" {
					if forkFrom, ok := base["forkFrom"].(map[string]any); ok {
						parentID, _ = forkFrom["cascadeId"].(string)
					}
				}
			}
			if parentID != "" {
				extra["trajectoryMetadata"] = map[string]any{
					"workspaceUris":        []string{wsURI},
					"projectId":            "prj-" + m.nodeTag + "-1",
					"parentConversationId": parentID,
				}
			}
		}
		m.AddCascade(cid, "Cascade "+cid, wsURI, extra)
		writeJSONResp(w, http.StatusOK, map[string]any{"cascadeId": cid})
	case "SendUserCascadeMessage":
		cid, _ := reqMap["cascadeId"].(string)
		m.mu.Lock()
		if _, exists := m.TrajectoryDetails[cid]; exists {
			if items, ok := reqMap["items"].([]any); ok {
				m.Steps[cid] = append(m.Steps[cid], map[string]any{
					"type":   "CORTEX_STEP_TYPE_USER_INPUT",
					"status": "CORTEX_STEP_STATUS_DONE",
					"userInput": map[string]any{
						"items": items,
					},
				})
				if traj, ok := m.TrajectoryDetails[cid]["trajectory"].(map[string]any); ok {
					traj["steps"] = m.Steps[cid]
				}
				m.TrajectoryDetails[cid]["numTotalSteps"] = len(m.Steps[cid])
			}
		}
		m.mu.Unlock()
		writeJSONResp(w, http.StatusOK, map[string]any{})
	case "DeleteCascadeTrajectory":
		cid, _ := reqMap["cascadeId"].(string)
		m.mu.Lock()
		delete(m.Trajectories, cid)
		delete(m.TrajectoryDetails, cid)
		delete(m.Steps, cid)
		m.mu.Unlock()
		writeJSONResp(w, http.StatusOK, map[string]any{})
	case "DeleteAgentMessage":
		writeJSONResp(w, http.StatusOK, map[string]any{})
	case "UpdateConversationAnnotations", "SetCascadeTrajectoryMetadata":
		cid, _ := reqMap["cascadeId"].(string)
		if cid == "" {
			if cids, ok := reqMap["cascadeIds"].([]any); ok && len(cids) > 0 {
				cid, _ = cids[0].(string)
			}
		}
		if ann, ok := reqMap["annotations"].(map[string]any); ok && cid != "" {
			m.mu.Lock()
			if sum, exists := m.Trajectories[cid]; exists {
				existing, _ := sum["annotations"].(map[string]any)
				if existing == nil {
					existing = map[string]any{}
				}
				for k, v := range ann {
					existing[k] = v
				}
				sum["annotations"] = existing
			}
			m.mu.Unlock()
		}
		writeJSONResp(w, http.StatusOK, map[string]any{})
	case "HandleCascadeUserInteraction", "CancelCascadeInvocation", "CancelCascadeSteps", "RevertToCascadeStep", "LoadTrajectory", "JetboxWriteState", "SendStepsToBackground":
		writeJSONResp(w, http.StatusOK, map[string]any{})
	case "ForceStopCascadeTree":
		cid, _ := reqMap["conversationId"].(string)
		m.mu.Lock()
		if sum, ok := m.Trajectories[cid]; ok {
			sum["status"] = "CASCADE_RUN_STATUS_IDLE"
		}
		if det, ok := m.TrajectoryDetails[cid]; ok {
			det["status"] = "CASCADE_RUN_STATUS_IDLE"
		}
		m.mu.Unlock()
		writeJSONResp(w, http.StatusOK, map[string]any{"stoppedConversationIds": []string{cid}})
	case "ForkConversation":
		m.mu.Lock()
		m.NextCascadeSeq++
		cid := fmt.Sprintf("fork-%s-%d", m.nodeTag, m.NextCascadeSeq)
		m.mu.Unlock()
		m.AddCascade(cid, "Fork "+cid, m.WorkspaceDir, nil)
		writeJSONResp(w, http.StatusOK, map[string]any{"newCascadeId": cid})
	case "GetRevertPreview":
		writeJSONResp(w, http.StatusOK, map[string]any{"preview": map[string]any{"files": []any{}}})
	case "GetChapterTitles":
		writeJSONResp(w, http.StatusOK, map[string]any{"chapters": []any{}})
	case "SearchConversations":
		writeJSONResp(w, http.StatusOK, map[string]any{"results": []any{}})
	case "GetModelResponse":
		writeJSONResp(w, http.StatusOK, map[string]any{"response": "OK"})
	case "GetUpdateStatus":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			return http.StatusOK, m.UpdateStatus
		})
	case "ApplyUpdate":
		writeJSONResp(w, http.StatusOK, map[string]any{"notifiedHost": true, "accepted": true})
	case "GetChangelog":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			return http.StatusOK, map[string]any{"path": m.ChangelogPath}
		})
	case "GetPermissionSettings":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			return http.StatusOK, m.Permissions
		})
	case "UpdatePermissionSettings":
		if preset, _ := reqMap["preset"].(string); preset != "" {
			m.mu.Lock()
			m.Permissions["globalPreset"] = preset
			m.mu.Unlock()
		}
		writeJSONResp(w, http.StatusOK, map[string]any{})
	case "FetchAdminControls":
		writeJSONResp(w, http.StatusOK, map[string]any{})
	case "GetArtifactSnapshots":
		cid, _ := reqMap["cascadeId"].(string)
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			snaps := m.ArtifactSnapshots[cid]
			if snaps == nil {
				snaps = []map[string]any{
					{
						"artifactName":        "plan.md",
						"artifactAbsoluteUri": "file://" + filepath.ToSlash(filepath.Join(m.WorkspaceDir, "brain", "plan.md")),
						"content":             "# Plan",
						"lastEdited":          "2026-12-01T17:00:00Z",
						"reviewState":         "PENDING",
						"artifactMetadata":    map[string]any{"summary": "plan"},
					},
				}
			}
			return http.StatusOK, map[string]any{"artifactSnapshots": snaps}
		})
	case "UpdatePRForWorktree":
		writeJSONResp(w, http.StatusOK, map[string]any{"prUrl": "https://github.com/org/repo/pull/1"})
	case "CreateWorktree":
		writeJSONResp(w, http.StatusOK, map[string]any{
			"worktreeDirUri": "file://" + filepath.ToSlash(filepath.Join(m.WorkspaceDir, "wt-1")),
			"worktreeName":   "wt-1",
		})
	case "CheckoutWorktree", "GetWorktreeDiff", "DeleteWorktree":
		writeJSONResp(w, http.StatusOK, map[string]any{})
	case "ListTerminals":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			return http.StatusOK, map[string]any{"terminals": m.Terminals}
		})
	case "CreateTerminal":
		m.mu.Lock()
		m.NextTerminalSeq++
		tid := fmt.Sprintf("term-%s-%d", m.nodeTag, m.NextTerminalSeq+1)
		m.Terminals = append(m.Terminals, map[string]any{
			"terminalId": tid,
			"title":      "zsh",
			"cwd":        m.WorkspaceDir,
		})
		m.mu.Unlock()
		writeJSONResp(w, http.StatusOK, map[string]any{"terminalId": tid})
	case "SendTerminalInput", "CloseTerminal":
		writeJSONResp(w, http.StatusOK, map[string]any{})
	case "StreamTerminalOutput":
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)
		_ = writeConnectEnvelope(w, flusher, 0, map[string]any{"data": "hello from " + m.nodeTag + "\n"})
		_ = writeConnectEnvelope(w, flusher, 2, map[string]any{})
	case "GetSidecars":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			return http.StatusOK, map[string]any{"sidecars": m.Sidecars}
		})
	case "ManageSidecar":
		writeJSONResp(w, http.StatusOK, map[string]any{})
	case "GetSidecarEvents":
		writeJSONResp(w, http.StatusOK, map[string]any{"events": []any{}})
	case "ReadProjects":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			return http.StatusOK, map[string]any{"projects": m.Projects}
		})
	case "ResolveFolder":
		writeJSONResp(w, http.StatusOK, map[string]any{"resourceType": "FOLDER_TYPE_GIT_FOLDER"})
	case "GetRepoInfos":
		writeJSONResp(w, http.StatusOK, map[string]any{
			"repos": []map[string]any{
				{"branches": []map[string]any{{"name": "main", "isCurrentBranch": true}}},
			},
		})
	case "CreateProject":
		writeJSONResp(w, http.StatusOK, map[string]any{})
	case "CloneGitHubRepo":
		writeJSONResp(w, http.StatusOK, map[string]any{"folderUri": "file://" + filepath.ToSlash(m.WorkspaceDir)})
	case "GetAllRules":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			rules := m.Rules
			if rules == nil {
				rules = []map[string]any{}
			}
			return http.StatusOK, map[string]any{"rules": rules}
		})
	case "ListBackgroundTasks":
		m.writeJSONRLocked(w, http.StatusOK, func() (int, any) {
			tasks := m.BackgroundTasks
			if tasks == nil {
				tasks = []map[string]any{}
			}
			return http.StatusOK, map[string]any{"tasks": tasks}
		})
	case "StreamAgentStateUpdates":
		cid, _ := reqMap["conversationId"].(string)
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)
		_ = writeConnectEnvelope(w, flusher, 0, map[string]any{
			"update": map[string]any{
				"conversationId": cid,
				"status":         "CASCADE_RUN_STATUS_IDLE",
			},
		})
		select {
		case <-r.Context().Done():
		case <-m.shutdownCh:
		}
	case "JetboxSubscribeToSummaries":
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)
		_ = writeConnectEnvelope(w, flusher, 0, map[string]any{"updates": map[string]any{}})
		select {
		case <-r.Context().Done():
		case <-m.shutdownCh:
		}
	default:
		writeJSONResp(w, http.StatusOK, map[string]any{})
	}
}

func (m *MockLanguageServer) writeJSONRLocked(w http.ResponseWriter, defaultStatus int, build func() (int, any)) {
	m.mu.RLock()
	code, payload := build()
	b, err := json.Marshal(payload)
	m.mu.RUnlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if code == 0 {
		code = defaultStatus
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connect-Protocol-Version", "1")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

func pathSuffixMethod(p string) string {
	idx := strings.LastIndex(p, "/")
	if idx < 0 {
		return p
	}
	return p[idx+1:]
}

func writeJSONResp(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connect-Protocol-Version", "1")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeConnectEnvelope(w io.Writer, flusher http.Flusher, flags byte, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var hdr [5]byte
	hdr[0] = flags
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(raw)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := w.Write(raw); err != nil {
		return err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

// =========================================================================
// MockAPNsServer & CaptureNotificationSender
// =========================================================================

// MockAPNsServer captures outgoing APNs alert, background, and live-activity requests.
type MockAPNsServer struct {
	Server *httptest.Server

	mu             sync.Mutex
	alerts         []notifier.APNsRelayAlertRequest
	backgrounds    []notifier.APNsRelayBackgroundRequest
	liveActivities []notifier.APNsLiveActivityRequest
}

// NewMockAPNsServer starts an httptest.Server emulating the Cloudflare APNs relay.
func NewMockAPNsServer(t *testing.T) *MockAPNsServer {
	t.Helper()
	m := &MockAPNsServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/push/alert", func(w http.ResponseWriter, r *http.Request) {
		var req notifier.APNsRelayAlertRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		m.alerts = append(m.alerts, req)
		m.mu.Unlock()
		writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("/v1/push/background", func(w http.ResponseWriter, r *http.Request) {
		var req notifier.APNsRelayBackgroundRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		m.backgrounds = append(m.backgrounds, req)
		m.mu.Unlock()
		writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("/v1/push/live-activity", func(w http.ResponseWriter, r *http.Request) {
		var req notifier.APNsLiveActivityRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		m.liveActivities = append(m.liveActivities, req)
		m.mu.Unlock()
		writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
	})
	m.Server = httptest.NewServer(mux)
	t.Cleanup(m.Server.Close)
	return m
}

func (m *MockAPNsServer) Alerts() []notifier.APNsRelayAlertRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]notifier.APNsRelayAlertRequest(nil), m.alerts...)
}

func (m *MockAPNsServer) Backgrounds() []notifier.APNsRelayBackgroundRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]notifier.APNsRelayBackgroundRequest(nil), m.backgrounds...)
}

func (m *MockAPNsServer) LiveActivities() []notifier.APNsLiveActivityRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]notifier.APNsLiveActivityRequest(nil), m.liveActivities...)
}

func (m *MockAPNsServer) Reset() {
	m.mu.Lock()
	m.alerts = nil
	m.backgrounds = nil
	m.liveActivities = nil
	m.mu.Unlock()
}

// CaptureNotificationSender implements notifier.NotificationSender in memory.
type CaptureNotificationSender struct {
	mu       sync.Mutex
	payloads []notifier.PushPayload
}

func NewCaptureNotificationSender() *CaptureNotificationSender {
	return &CaptureNotificationSender{}
}

func (c *CaptureNotificationSender) Send(_ context.Context, payload notifier.PushPayload) error {
	c.mu.Lock()
	c.payloads = append(c.payloads, payload)
	c.mu.Unlock()
	return nil
}

func (c *CaptureNotificationSender) Payloads() []notifier.PushPayload {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]notifier.PushPayload(nil), c.payloads...)
}

func (c *CaptureNotificationSender) Reset() {
	c.mu.Lock()
	c.payloads = nil
	c.mu.Unlock()
}

// =========================================================================
// GatewayStack (Full Production-Parity Hub / Node Middleware Stack)
// =========================================================================

// GatewayStackOptions configures a GatewayStack acting as either a Hub or Node.
type GatewayStackOptions struct {
	Env                 *IsolatedEnv
	Name                string
	Headless            bool
	UseTLS              bool
	TrustLAN            bool
	ListenLoopback      bool
	TunnelEnabled       bool
	ForceE2EE           bool
	RelayDisableWeb     bool
	SimulateRelay       bool // When true alongside ForceE2EE, forces RelayTransport tagging even for loopback requests
	StrictReplay        bool
	ReadOnlyDefault     string
	WriteDefault        string
	HubSecret           string
	StaticNodes         []string
	ProbeTimeout        time.Duration
	ListTimeout         time.Duration
	ProbeInterval       time.Duration
	MockLS              *MockLanguageServer
	APNsRelayURL        string
	LiveActivityPush    bool
	PushRedact          bool
	PushRedactKeepLabel bool
	IsHub               bool
	FixedPort           int
	NodeAgentOpts       *hub.NodeAgentOptions
}

// GatewayStack holds a running Hub or Node Gateway HTTP+WS+E2EE stack.
type GatewayStack struct {
	Env         *IsolatedEnv
	Server      *httptest.Server
	InnerWS     *httptest.Server
	Hub         *hub.Hub
	NodeAgent   *hub.NodeAgent
	AuthStore   *auth.AuthStore
	AuthHandler *auth.AuthHandler
	PairingMgr  *auth.PairingManager
	Proxy       *proxy.Proxy
	Notifier    *notifier.Notifier
	PushCapture *CaptureNotificationSender
	E2EEID      *e2ee.Identity
	MockLS      *MockLanguageServer
	UseTLS      bool
	DataDir     string

	cancel   context.CancelFunc
	stopOnce sync.Once
}

// StartHubStack builds and starts a full Gateway + Hub stack mirroring cmd/gateway/main.go.
func StartHubStack(t *testing.T, opts GatewayStackOptions) *GatewayStack {
	t.Helper()
	opts.IsHub = true
	return startGatewayStack(t, opts)
}

// StartNodeStack builds and starts a full Gateway + NodeAgent stack mirroring cmd/gateway/main.go.
func StartNodeStack(t *testing.T, opts GatewayStackOptions) *GatewayStack {
	t.Helper()
	opts.IsHub = false
	return startGatewayStack(t, opts)
}

// RestartHubStack stops prev (flushing hub_routes.json & hub_nodes.json) and starts a new Hub
// pointing at the same DataDir and Env.
func RestartHubStack(t *testing.T, prev *GatewayStack, opts GatewayStackOptions) *GatewayStack {
	t.Helper()
	if opts.Env == nil && prev != nil {
		opts.Env = prev.Env
	}
	if opts.Name == "" && prev != nil && prev.Hub != nil {
		opts.Name = prev.Hub.HubName()
	}
	if opts.HubSecret == "" && prev != nil && prev.Hub != nil {
		opts.HubSecret = prev.Hub.Secret()
	}
	if opts.FixedPort == 0 && prev != nil && prev.Server != nil && prev.Server.Listener != nil {
		if ta, ok := prev.Server.Listener.Addr().(*net.TCPAddr); ok && ta.Port > 0 {
			opts.FixedPort = ta.Port
		}
	}
	if prev != nil {
		prev.Stop()
	}
	opts.IsHub = true
	return startGatewayStack(t, opts)
}

func startGatewayStack(t *testing.T, opts GatewayStackOptions) *GatewayStack {
	t.Helper()
	if opts.Env == nil {
		opts.Env = NewIsolatedEnv(t)
	}
	dataDir := opts.Env.DataDir
	if opts.Name == "" {
		if opts.IsHub {
			opts.Name = "E2E-Hub"
		} else {
			opts.Name = "E2E-Node"
		}
	}

	var ln net.Listener
	var err error
	if opts.FixedPort > 0 {
		ln, err = net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", opts.FixedPort))
	}
	if ln == nil {
		ln, err = net.Listen("tcp4", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	scheme := "http"
	if opts.UseTLS {
		scheme = "https"
	}
	advertiseURL := fmt.Sprintf("%s://127.0.0.1:%d", scheme, port)

	var insp inspector.UpstreamDiscoverer
	if opts.MockLS != nil {
		insp = opts.MockLS.Discoverer
	} else {
		insp = NewMockUpstreamDiscoverer(nil)
	}
	p := proxy.NewProxy(insp)
	p.SetGatewayVersion("1.3.0-e2e")
	if opts.MockLS != nil {
		p.SetTestUpstream(opts.MockLS.Port, opts.MockLS.CSRFToken)
	}

	authStore, err := auth.NewAuthStore(opts.Env.AuthStorePath)
	if err != nil {
		_ = ln.Close()
		t.Fatalf("NewAuthStore: %v", err)
	}
	pairingMgr := auth.NewPairingManager()
	authHandler := auth.NewAuthHandler(authStore, pairingMgr, "127.0.0.1", port, opts.UseTLS)

	e2eeID, err := e2ee.LoadOrCreateIdentity(dataDir)
	if err != nil {
		_ = ln.Close()
		authHandler.Close()
		authStore.Close()
		t.Fatalf("LoadOrCreateIdentity: %v", err)
	}
	if opts.IsHub {
		auth.SetDefaultE2EEPubKey(e2eeID.PublicKeyB64())
	}
	authHandler.SetE2EEIdentity(e2eeID)
	gwID := e2eeID.GatewayID()
	authHandler.SetGatewayIdentity(gwID, opts.Name)
	p.SetGatewayIdentity(gwID, opts.Name)
	authHandler.SetForceE2EE(opts.ForceE2EE)

	notifCfg := config.GetNotificationConfig()
	notifCfg.PushStorePath = opts.Env.PushStorePath
	notifCfg.PushRedact = notifCfg.PushRedact || opts.PushRedact
	notifCfg.PushRedactKeepLabel = notifCfg.PushRedactKeepLabel || opts.PushRedactKeepLabel
	if opts.APNsRelayURL != "" {
		notifCfg.APNSEnabled = true
		notifCfg.APNSRelayURL = strings.TrimRight(opts.APNsRelayURL, "/")
		notifCfg.LiveActivityPushEnabled = opts.LiveActivityPush
		notifCfg.Enabled = true
	}
	notif := notifier.NewNotifier(notifCfg)
	notif.SetGatewayIdentity(gwID, opts.Name)
	alertPrefsStore := notifier.NewAlertPreferencesStore(filepath.Join(dataDir, "notification_prefs.json"))
	notif.SetAlertPreferencesStore(alertPrefsStore)
	pushCapture := NewCaptureNotificationSender()
	notif.AddSender(pushCapture)

	p.SetDeviceIDResolver(func(r *http.Request) string {
		if dev, ok := auth.DeviceFromContext(r.Context()); ok && dev != nil {
			return dev.DeviceID
		}
		return ""
	})
	if pushStore, storeErr := notifier.NewPushDeviceStore(notifCfg.PushStorePath); storeErr == nil {
		notif.AttachPushStore(pushStore)
		if notifCfg.APNSEnabled {
			apnsClient := notifier.NewAPNsRelayClient(notifCfg.APNSRelayURL, pushStore)
			apnsClient.SetRedact(notifCfg.PushRedact)
			apnsClient.SetRedactKeepLabel(notifCfg.PushRedactKeepLabel)
			notif.AttachAPNsClient(apnsClient, notifCfg.LiveActivityPushEnabled)
			if la := notif.LiveActivity(); la != nil {
				la.SetRedact(notifCfg.PushRedact)
				la.SetRedactKeepLabel(notifCfg.PushRedactKeepLabel)
				la.SetActiveStreamChecker(p.HasActiveDeviceStream)
			}
		}
		authStore.SetOnDeviceRemoved(func(deviceID string) {
			pushStore.RemoveDevice(deviceID)
		})
		authStore.SetOnClearAll(func() {
			pushStore.ClearAll()
		})
	}
	p.SetNotificationSink(notif)

	ctx, cancel := context.WithCancel(context.Background())
	var hubMgr *hub.Hub
	var nodeAgent *hub.NodeAgent
	if opts.IsHub {
		hubMgr, err = hub.NewHub(hub.Options{
			HubID:            gwID,
			HubName:          opts.Name,
			Headless:         opts.Headless,
			LocalPort:        port,
			DataDir:          dataDir,
			Secret:           opts.HubSecret,
			StaticNodes:      opts.StaticNodes,
			DisableDiscovery: true,
			AdvertiseURL:     advertiseURL,
			ProbeTimeout:     opts.ProbeTimeout,
			ListTimeout:      opts.ListTimeout,
			ProbeInterval:    opts.ProbeInterval,
			ReadOnlyDefault:  opts.ReadOnlyDefault,
			WriteDefault:     opts.WriteDefault,
			Proxy:            p,
			Inspector:        insp,
			Notifier:         notif,
		})
		if err != nil {
			cancel()
			_ = ln.Close()
			authHandler.Close()
			authStore.Close()
			t.Fatalf("NewHub: %v", err)
		}
		hubMgr.Start(ctx)
	} else {
		var naOpts hub.NodeAgentOptions
		if opts.NodeAgentOpts != nil {
			naOpts = *opts.NodeAgentOpts
		}
		if naOpts.DataDir == "" {
			naOpts.DataDir = dataDir
		}
		if naOpts.NodeName == "" {
			naOpts.NodeName = opts.Name
		}
		if naOpts.HTTPPort == 0 {
			naOpts.HTTPPort = port
		}
		if naOpts.AdvertiseBaseURL == "" && !naOpts.UseTunnel && !naOpts.PassiveStandalone {
			naOpts.AdvertiseBaseURL = advertiseURL
		}
		if naOpts.Version == "" {
			naOpts.Version = "1.3.0-e2e"
		}
		naOpts.DisableDiscovery = true
		if naOpts.IsLSHealthy == nil {
			naOpts.IsLSHealthy = func() bool {
				cur := insp.Current()
				return cur != nil && cur.IsHealthy && cur.Port > 0
			}
		}
		if naOpts.Notifier == nil {
			naOpts.Notifier = notif
		}
		nodeAgent, err = hub.NewNodeAgent(naOpts)
		if err != nil {
			cancel()
			_ = ln.Close()
			authHandler.Close()
			authStore.Close()
			t.Fatalf("NewNodeAgent: %v", err)
		}
		nodeAgent.Start(ctx)
	}

	authPolicy := auth.AuthPolicy{
		TunnelEnabled:  opts.TunnelEnabled,
		ListenLoopback: opts.ListenLoopback,
		TrustLAN:       opts.TrustLAN,
	}
	if hubMgr != nil {
		authPolicy.HubTokenValidator = hubMgr.ValidateHubAuthToken
	} else if nodeAgent != nil {
		authPolicy.HubTokenValidator = nodeAgent.ValidateHubRequestToken
	}
	authHandler.SetAuthPolicy(authPolicy)

	var innerWSServer *httptest.Server
	localWSAddrFn := func() string {
		if innerWSServer != nil {
			return strings.TrimPrefix(innerWSServer.URL, "http://")
		}
		return ""
	}

	finalRouter := buildGatewayRouter(authStore, authHandler, p, insp, notif, time.Now(), authPolicy, e2eeID, hubMgr, nodeAgent, localWSAddrFn, opts)
	innerWSServer = httptest.NewServer(finalRouter)

	mainHandler := finalRouter
	if opts.ForceE2EE {
		mainHandler = wrapForceE2EE(finalRouter, opts.RelayDisableWeb, opts.SimulateRelay)
	}

	srv := httptest.NewUnstartedServer(mainHandler)
	srv.Listener = ln
	if opts.UseTLS {
		srv.StartTLS()
	} else {
		srv.Start()
	}

	st := &GatewayStack{
		Env:         opts.Env,
		Server:      srv,
		InnerWS:     innerWSServer,
		Hub:         hubMgr,
		NodeAgent:   nodeAgent,
		AuthStore:   authStore,
		AuthHandler: authHandler,
		PairingMgr:  pairingMgr,
		Proxy:       p,
		Notifier:    notif,
		PushCapture: pushCapture,
		E2EEID:      e2eeID,
		MockLS:      opts.MockLS,
		UseTLS:      opts.UseTLS,
		DataDir:     dataDir,
		cancel:      cancel,
	}
	t.Cleanup(st.Stop)
	return st
}

// URL returns the server's base URL (http://... or https://...).
func (s *GatewayStack) URL() string {
	if s == nil || s.Server == nil {
		return ""
	}
	return s.Server.URL
}

// IssuePairingCode generates a one-time pairing code directly via PairingMgr,
// allowing SimulateRelay tests (where POST /api/v1/auth/session returns 426) to pair via PairEncrypted.
func (s *GatewayStack) IssuePairingCode() (string, error) {
	if s == nil || s.PairingMgr == nil {
		return "", fmt.Errorf("gateway stack pairing manager is nil")
	}
	sess, err := s.PairingMgr.GenerateSession(0)
	if err != nil {
		return "", err
	}
	return sess.Code, nil
}

// Stop shuts down the Hub/NodeAgent, closes HTTP listeners/active connections before Proxy.Shutdown
// (preventing incoming /gateway/events requests from re-acquiring summariesHub), and drains servers.
func (s *GatewayStack) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		if s.Hub != nil {
			s.Hub.Stop()
		}
		if s.Server != nil && s.Server.Config != nil {
			_ = s.Server.Config.Close()
		}
		if s.InnerWS != nil && s.InnerWS.Config != nil {
			_ = s.InnerWS.Config.Close()
		}
		if s.Proxy != nil {
			s.Proxy.Shutdown()
		}
		if s.AuthHandler != nil {
			s.AuthHandler.Close()
		}
		if s.AuthStore != nil {
			s.AuthStore.Close()
		}
		if s.InnerWS != nil {
			s.InnerWS.Close()
		}
		if s.Server != nil {
			s.Server.Close()
		}
	})
}

// NewClient constructs an opaque-box Client targeting this GatewayStack.
func (s *GatewayStack) NewClient() *Client {
	return NewClient(s.URL(), s.UseTLS)
}

func wrapForceE2EE(router http.Handler, disableWeb, alwaysRelay bool) http.Handler {
	guarded := e2ee.RelayGuardMiddlewareWithOptions(router, e2ee.RelayGuardOptions{DisableWeb: disableWeb})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requiresE2EE := alwaysRelay || auth.IsProxiedRequest(r) ||
			(!auth.IsLoopbackAddr(r.RemoteAddr) && !auth.IsPrivateLANAddr(r.RemoteAddr))
		if requiresE2EE {
			r = r.WithContext(e2ee.WithRelayTransport(r.Context()))
			guarded.ServeHTTP(w, r)
			return
		}
		router.ServeHTTP(w, r)
	})
}

func buildGatewayRouter(
	authStore *auth.AuthStore,
	authHandler *auth.AuthHandler,
	p *proxy.Proxy,
	insp inspector.UpstreamDiscoverer,
	notif *notifier.Notifier,
	startTime time.Time,
	authPolicy auth.AuthPolicy,
	e2eeID *e2ee.Identity,
	hubMgr *hub.Hub,
	nodeAgent *hub.NodeAgent,
	localWSAddr func() string,
	opts GatewayStackOptions,
) http.Handler {
	rootMux := http.NewServeMux()
	webHandler := web.Handler()

	e2eeHandler := &e2ee.Handler{
		Identity: e2eeID,
		LookupKey: func(deviceID string) ([]byte, bool) {
			return authStore.GetDeviceE2EEKey(deviceID)
		},
		ValidateToken: func(rawToken string) (string, bool) {
			dev, ok := authStore.ValidateToken(rawToken)
			if !ok || dev == nil {
				return "", false
			}
			return dev.DeviceID, true
		},
		LocalWSAddr:    localWSAddr,
		PairDispatcher: authHandler.PairFromEncryptedPayload,
		StrictReplay:   opts.StrictReplay,
	}

	rootMux.HandleFunc("/api/v1/auth/pair", authHandler.HandlePair)
	rootMux.HandleFunc("/api/v1/auth/unpair", authHandler.HandleUnpair)
	rootMux.HandleFunc("/api/v1/auth/logout", authHandler.HandleLogout)
	rootMux.HandleFunc("/api/v1/auth/session", authHandler.HandleNewPairingSession)
	rootMux.HandleFunc("/api/v1/auth/endpoints", authHandler.HandleEndpoints)
	rootMux.HandleFunc("POST /api/v1/auth/e2ee/upgrade", authHandler.HandleE2EEUpgrade)
	rootMux.HandleFunc("POST /api/v1/auth/ws-ticket", authHandler.HandleWSTicket)
	rootMux.HandleFunc("/api/v1/e2ee/rpc", e2eeHandler.HandleRPC)
	rootMux.HandleFunc("/api/v1/e2ee/pair", e2eeHandler.HandleEncryptedPair)
	rootMux.HandleFunc("/api/v1/e2ee/ws", e2eeHandler.HandleWS)
	rootMux.HandleFunc("/api/v1/devices/", authHandler.HandleDevices)
	rootMux.HandleFunc("/api/v1/devices", authHandler.HandleDevices)

	rootMux.HandleFunc("POST /api/v1/device/push-token", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Platform              string `json:"platform"`
			TokenType             string `json:"token_type"`
			Token                 string `json:"token"`
			FCMToken              string `json:"fcm_token"`
			DeviceToken           string `json:"device_token"`
			APNSEnv               string `json:"apns_env"`
			CascadeID             string `json:"cascade_id"`
			DeviceID              string `json:"device_id"`
			NotificationsEnabled  *bool  `json:"notifications_enabled"`
			LiveActivitiesEnabled *bool  `json:"live_activities_enabled"`
			SoundComplete         string `json:"sound_complete"`
			SoundAction           string `json:"sound_action"`
			Lang                  string `json:"lang"`
			ShowGatewayLabel      *bool  `json:"show_gateway_label"`
			GatewayLabel          string `json:"gateway_label"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		authedDev, _ := auth.DeviceFromContext(r.Context())
		if authedDev != nil && strings.HasPrefix(authedDev.DeviceID, "lan-") {
			writeJSONResp(w, http.StatusForbidden, map[string]string{"error": "forbidden: pairing required to register push tokens"})
			return
		}
		platform := strings.ToLower(strings.TrimSpace(req.Platform))
		tokenType := strings.ToLower(strings.TrimSpace(req.TokenType))
		pushToken := strings.TrimSpace(req.Token)
		if pushToken == "" {
			pushToken = strings.TrimSpace(req.FCMToken)
		}
		if pushToken == "" {
			pushToken = strings.TrimSpace(req.DeviceToken)
		}
		deviceID := strings.TrimSpace(req.DeviceID)
		if authedDev != nil && authedDev.DeviceID != "" && authedDev.DeviceID != "admin-local" {
			if deviceID != "" && deviceID != authedDev.DeviceID {
				writeJSONResp(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			deviceID = authedDev.DeviceID
		} else if deviceID == "" {
			if authedDev != nil && authedDev.DeviceID != "" {
				deviceID = authedDev.DeviceID
			} else {
				deviceID = "ios-default"
			}
		}

		if platform == "ios" || (platform != "android" && (tokenType == "alert" || tokenType == "live_activity_start" || tokenType == "live_activity_update" || tokenType == "preferences")) {
			if notif == nil || notif.APNsClient() == nil {
				writeJSONResp(w, http.StatusServiceUnavailable, map[string]string{"error": "apns relay is disabled on gateway"})
				return
			}
			store := notif.APNsClient().Store()
			if tokenType == "" {
				tokenType = "alert"
			}
			var err error
			switch tokenType {
			case "alert":
				err = store.UpsertAlertToken(deviceID, "ios", pushToken, req.APNSEnv, req.NotificationsEnabled, req.LiveActivitiesEnabled)
				if err == nil && (req.SoundComplete != "" || req.SoundAction != "") {
					err = store.UpdateSoundPreferences(deviceID, req.SoundComplete, req.SoundAction)
				}
			case "live_activity_start":
				err = store.UpsertLiveActivityStartToken(deviceID, "ios", pushToken, req.APNSEnv, req.LiveActivitiesEnabled)
			case "live_activity_update":
				err = store.UpsertLiveActivityToken(deviceID, "ios", req.CascadeID, pushToken, req.APNSEnv)
			case "preferences":
				err = store.UpdatePreferences(deviceID, req.NotificationsEnabled, req.LiveActivitiesEnabled)
				if err == nil && (req.SoundComplete != "" || req.SoundAction != "") {
					err = store.UpdateSoundPreferences(deviceID, req.SoundComplete, req.SoundAction)
				}
			default:
				writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "unsupported token_type"})
				return
			}
			if err != nil {
				writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			if strings.TrimSpace(req.Lang) != "" {
				_ = store.UpdateLanguage(deviceID, req.Lang)
			}
			if req.ShowGatewayLabel != nil || strings.TrimSpace(req.GatewayLabel) != "" {
				_ = store.UpdateGatewayLabel(deviceID, req.ShowGatewayLabel, req.GatewayLabel)
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"status":     "ok",
				"platform":   "ios",
				"token_type": tokenType,
				"device_id":  deviceID,
			})
			return
		}
		if err := notif.UpsertFCMDevice(deviceID, pushToken, req.Lang, req.NotificationsEnabled, req.ShowGatewayLabel, req.GatewayLabel); err != nil {
			writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]string{"status": "ok", "platform": req.Platform, "device_id": deviceID})
	})

	rootMux.HandleFunc("DELETE /api/v1/device/push-token", func(w http.ResponseWriter, r *http.Request) {
		authedDev, _ := auth.DeviceFromContext(r.Context())
		if authedDev != nil && strings.HasPrefix(authedDev.DeviceID, "lan-") {
			writeJSONResp(w, http.StatusForbidden, map[string]string{"error": "forbidden: pairing required to remove push tokens"})
			return
		}
		requestedID := strings.TrimSpace(r.URL.Query().Get("device_id"))
		deviceID := requestedID
		if authedDev != nil && authedDev.DeviceID != "" {
			if authedDev.DeviceID != "admin-local" {
				if requestedID != "" && requestedID != authedDev.DeviceID {
					writeJSONResp(w, http.StatusForbidden, map[string]string{"error": "forbidden: cannot remove another device's push token"})
					return
				}
				deviceID = authedDev.DeviceID
			} else if deviceID == "" {
				deviceID = authedDev.DeviceID
			}
		}
		if deviceID == "" {
			writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "device_id is required"})
			return
		}
		tokenType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("token_type")))
		cascadeID := strings.TrimSpace(r.URL.Query().Get("cascade_id"))
		if notif != nil {
			if store := notif.PushStore(); store != nil {
				switch tokenType {
				case "live_activity_update":
					if cascadeID != "" {
						store.RemoveLiveActivityToken(deviceID, cascadeID)
					}
				case "alert":
					store.ClearAlertToken(deviceID, "")
				case "fcm":
					store.ClearFCMToken(deviceID, "")
				case "live_activity_start":
					store.ClearLiveActivityStartToken(deviceID, "")
				default:
					store.RemoveDevice(deviceID)
				}
			}
		}
		writeJSONResp(w, http.StatusOK, map[string]string{
			"status":    "ok",
			"device_id": deviceID,
		})
	})

	rootMux.HandleFunc("GET /api/v1/push/preferences", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, http.StatusOK, notif.AlertPreferences())
	})
	rootMux.HandleFunc("POST /api/v1/push/preferences", func(w http.ResponseWriter, r *http.Request) {
		var patch notifier.AlertPreferencesPatch
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		updated, err := notif.UpdateAlertPreferences(patch)
		if err != nil {
			writeJSONResp(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSONResp(w, http.StatusOK, updated)
	})

	rootMux.Handle("GET /api/v1/files/content", web.GzipHandler(http.HandlerFunc(p.HandleFileContent)))
	rootMux.Handle("GET /api/v1/files/raw", web.GzipHandler(http.HandlerFunc(p.HandleFileRaw)))
	rootMux.Handle("GET /api/v1/files/wechat-chat", web.GzipHandler(http.HandlerFunc(p.HandleWeChatChatArchive)))
	rootMux.Handle("GET /api/v1/files/zip-entry", web.GzipHandler(http.HandlerFunc(p.HandleZipEntry)))
	rootMux.HandleFunc("POST /api/v1/attachments", p.HandleAttachmentUpload)

	rootMux.Handle("/api/", web.GzipHandler(p))
	rootMux.Handle("/gateway/", web.GzipHandler(p))
	rootMux.Handle("/static/artifacts/", web.GzipHandler(p))
	rootMux.Handle("/connect-websocket", p)
	rootMux.Handle("/voice/ws", p)
	rootMux.Handle("/voice/health", p)
	rootMux.Handle("/exa.language_server_pb.", web.GzipHandler(p))
	rootMux.Handle("/exa.language_server_pb.LanguageServerService/", web.GzipHandler(p))

	rootMux.HandleFunc("GET /api/v1/version", func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]string{
			"version":  "1.3.0-e2e",
			"app_name": "Multigravity",
			"os":       runtime.GOOS,
		})
	})
	rootMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		pk := authHandler.E2EEPubKey()
		if e2ee.IsRelayTransport(r.Context()) && opts.RelayDisableWeb {
			if pk != "" {
				w.Header().Set(e2ee.HeaderE2EECaps, e2ee.SupportedCaps)
			}
			writeJSONResp(w, http.StatusOK, map[string]any{
				"status":        "ok",
				"e2ee":          pk != "",
				"e2ee_required": true,
				"e2ee_caps":     e2ee.SupportedCapsList(),
			})
			return
		}
		resp := map[string]any{
			"status":   "ok",
			"version":  "1.3.0-e2e",
			"os":       runtime.GOOS,
			"platform": runtime.GOOS,
		}
		if pk != "" {
			w.Header().Set(e2ee.HeaderE2EECaps, e2ee.SupportedCaps)
			resp["e2ee"] = true
			resp["e2ee_pub"] = pk
			resp["e2ee_caps"] = e2ee.SupportedCapsList()
		}
		if e2ee.IsRelayTransport(r.Context()) {
			resp["e2ee_required"] = true
		}
		writeJSONResp(w, http.StatusOK, resp)
	})
	rootMux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		cur := insp.Current()
		isReady := cur != nil && cur.IsHealthy && cur.Port > 0
		status := "ready"
		code := http.StatusOK
		if !isReady {
			status = "not_ready"
			code = http.StatusServiceUnavailable
		}
		writeJSONResp(w, code, map[string]any{
			"status":         status,
			"version":        "1.3.0-e2e",
			"os":             runtime.GOOS,
			"platform":       runtime.GOOS,
			"uptime_seconds": int(time.Since(startTime).Seconds()),
		})
	})
	rootMux.HandleFunc("GET /pwa", webHandler.ServeHTTP)
	rootMux.Handle("/", webHandler)

	var innerHandler http.Handler = rootMux
	if hubMgr != nil {
		innerHandler = hubMgr.WrapHandler(rootMux)
	} else if nodeAgent != nil {
		innerHandler = nodeAgent.WrapHandler(rootMux)
	}

	endpointHeadersMiddleware := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cloudURL := authHandler.CloudURLForRequest(r); cloudURL != "" && authHandler.RequestAuthorized(r) {
			w.Header().Set("X-Antigravity-Cloud-URL", cloudURL)
		}
		innerHandler.ServeHTTP(w, r)
	})

	routeBodyLimit := func(r *http.Request) int64 {
		if r.Method == http.MethodPost {
			switch r.URL.Path {
			case "/api/v1/attachments":
				if !e2ee.IsRelayTransport(r.Context()) && !e2ee.IsE2EEDecrypted(r.Context()) {
					return proxy.DirectAttachmentRouteMaxBytes()
				}
				return e2ee.MaxRelayPayloadBytes
			case "/api/v1/e2ee/rpc":
				return e2ee.MaxEncryptedRPCBytes
			}
		}
		return 64 * 1024 * 1024
	}

	bodyLimited := auth.MaxBytesMiddlewareFunc(routeBodyLimit, endpointHeadersMiddleware)
	finalRouter := auth.SecurityHeadersMiddleware(auth.AuthMiddlewareWithPolicy(authStore, bodyLimited, authPolicy))
	e2eeHandler.InnerHandler = finalRouter
	return finalRouter
}

// =========================================================================
// Node Helpers (LAN, Tunnel, PassiveStandalone, Policy)
// =========================================================================

// NodeStackOptions configures a managed LAN, Tunnel, or Standalone node attached to a Hub.
type NodeStackOptions struct {
	Name              string
	Env               *IsolatedEnv
	MockLS            *MockLanguageServer
	HubSecret         string
	JoinCode          string
	ReadOnly          bool
	DenyPaths         []string
	PassiveStandalone bool
	OnPairPrompt      func(hubName, requesterIP, code string)
}

// NodeStack bundles a running GatewayStack + MockLanguageServer + registered NodeID.
type NodeStack struct {
	Stack  *GatewayStack
	MockLS *MockLanguageServer
	NodeID string
}

// StartLANNode boots a GatewayStack with NodeAgent in LAN mode, registers it with hubStack,
// applies optional ReadOnly/DenyPaths policy, and waits until Online.
func StartLANNode(t *testing.T, hubStack *GatewayStack, opts NodeStackOptions) *NodeStack {
	t.Helper()
	if opts.Env == nil {
		opts.Env = NewNodeEnv(t)
	}
	if opts.MockLS == nil {
		opts.MockLS = NewMockLanguageServer(t, MockLSOptions{
			WorkspaceDir: opts.Env.WorkspaceRoot,
			NodeTag:      "lan-" + randomHex(3),
		})
	}
	if opts.Name == "" {
		opts.Name = "LAN-Node-" + randomHex(2)
	}
	secret := opts.HubSecret
	if secret == "" && opts.JoinCode == "" && hubStack != nil && hubStack.Hub != nil {
		secret = hubStack.Hub.Secret()
	}

	st := StartNodeStack(t, GatewayStackOptions{
		Env:    opts.Env,
		Name:   opts.Name,
		MockLS: opts.MockLS,
		NodeAgentOpts: &hub.NodeAgentOptions{
			DataDir:            opts.Env.DataDir,
			NodeName:           opts.Name,
			HubURL:             hubStack.URL(),
			HubSecret:          secret,
			JoinCode:           opts.JoinCode,
			DisableDiscovery:   true,
			UseTunnel:          false,
			InsecureSkipVerify: hubStack != nil && hubStack.UseTLS,
		},
	})
	nid := st.NodeAgent.NodeID()
	WaitForNodeOnline(t, hubStack, nid, false, 6*time.Second)
	if opts.ReadOnly || len(opts.DenyPaths) > 0 {
		SetNodePolicy(t, hubStack, nid, opts.ReadOnly, opts.DenyPaths)
	}
	return &NodeStack{Stack: st, MockLS: opts.MockLS, NodeID: nid}
}

// StartTunnelNode boots a GatewayStack with NodeAgent in WSS/yamux reverse-tunnel mode,
// waits until Transport == hub.TransportTunnel && TunnelConnected && Online, and applies optional policy.
func StartTunnelNode(t *testing.T, hubStack *GatewayStack, opts NodeStackOptions) *NodeStack {
	t.Helper()
	if opts.Env == nil {
		opts.Env = NewNodeEnv(t)
	}
	if opts.MockLS == nil {
		opts.MockLS = NewMockLanguageServer(t, MockLSOptions{
			WorkspaceDir: opts.Env.WorkspaceRoot,
			NodeTag:      "tun-" + randomHex(3),
		})
	}
	if opts.Name == "" {
		opts.Name = "Tunnel-Node-" + randomHex(2)
	}
	secret := opts.HubSecret
	if secret == "" && opts.JoinCode == "" && hubStack != nil && hubStack.Hub != nil {
		secret = hubStack.Hub.Secret()
	}

	st := StartNodeStack(t, GatewayStackOptions{
		Env:    opts.Env,
		Name:   opts.Name,
		MockLS: opts.MockLS,
		NodeAgentOpts: &hub.NodeAgentOptions{
			DataDir:            opts.Env.DataDir,
			NodeName:           opts.Name,
			HubURL:             hubStack.URL(),
			HubSecret:          secret,
			JoinCode:           opts.JoinCode,
			DisableDiscovery:   true,
			UseTunnel:          true,
			InsecureSkipVerify: hubStack != nil && hubStack.UseTLS,
		},
	})
	nid := st.NodeAgent.NodeID()
	WaitForNodeOnline(t, hubStack, nid, true, 8*time.Second)
	if opts.ReadOnly || len(opts.DenyPaths) > 0 {
		SetNodePolicy(t, hubStack, nid, opts.ReadOnly, opts.DenyPaths)
	}
	return &NodeStack{Stack: st, MockLS: opts.MockLS, NodeID: nid}
}

// StartStandaloneNode boots a PassiveStandalone node (for /gateway/hub/pair/{start,confirm} tests).
func StartStandaloneNode(t *testing.T, opts NodeStackOptions) *NodeStack {
	t.Helper()
	if opts.Env == nil {
		opts.Env = NewNodeEnv(t)
	}
	if opts.MockLS == nil {
		opts.MockLS = NewMockLanguageServer(t, MockLSOptions{
			WorkspaceDir: opts.Env.WorkspaceRoot,
			NodeTag:      "std-" + randomHex(3),
		})
	}
	if opts.Name == "" {
		opts.Name = "Standalone-" + randomHex(2)
	}
	st := StartNodeStack(t, GatewayStackOptions{
		Env:    opts.Env,
		Name:   opts.Name,
		MockLS: opts.MockLS,
		NodeAgentOpts: &hub.NodeAgentOptions{
			DataDir:           opts.Env.DataDir,
			NodeName:          opts.Name,
			DisableDiscovery:  true,
			PassiveStandalone: true,
			ListenLoopback:    true,
			OnPairPrompt:      opts.OnPairPrompt,
		},
	})
	return &NodeStack{Stack: st, MockLS: opts.MockLS, NodeID: st.NodeAgent.NodeID()}
}

// WaitForNodeOnline polls hubStack.Hub.BuildStatusResponse(false) until nodeID is Online
// (and TunnelConnected with TransportTunnel if wantTunnel is true).
func WaitForNodeOnline(t *testing.T, hubStack *GatewayStack, nodeID string, wantTunnel bool, timeout time.Duration) hub.NodeStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		status := hubStack.Hub.BuildStatusResponse(false)
		for _, n := range status.Nodes {
			if n.ID == nodeID && n.Online {
				if !wantTunnel || (n.Transport == hub.TransportTunnel && n.TunnelConnected) {
					return n
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	status := hubStack.Hub.BuildStatusResponse(false)
	t.Fatalf("timed out waiting for node %q online (wantTunnel=%v); status=%+v", nodeID, wantTunnel, status.Nodes)
	return hub.NodeStatus{}
}

// SetNodePolicy updates ReadOnly and DenyPaths on nodeID via hubStack.Hub.Store().
// When clearing ReadOnly from true -> false, it removes and re-upserts because Store.UpsertNode
// preserves prev.ReadOnly == true (store.go:208).
func SetNodePolicy(t *testing.T, hubStack *GatewayStack, nodeID string, readOnly bool, denyPaths []string) {
	t.Helper()
	store := hubStack.Hub.Store()
	cfg, ok := store.GetNode(nodeID)
	if !ok {
		t.Fatalf("SetNodePolicy: node %q not found", nodeID)
	}
	if !readOnly && cfg.ReadOnly {
		store.RemoveNode(nodeID)
	}
	cfg.ReadOnly = readOnly
	cfg.DenyPaths = append([]string(nil), denyPaths...)
	if _, err := store.UpsertNode(cfg); err != nil {
		t.Fatalf("SetNodePolicy UpsertNode(%s): %v", nodeID, err)
	}
}

// =========================================================================
// Opaque-Box HTTP / WebSocket / E2EE Client Helpers
// =========================================================================

// Client performs opaque-box HTTP, WebSocket, and E2EE RPC/WS calls against a GatewayStack.
type Client struct {
	BaseURL          string
	HTTPClient       *http.Client
	InsecureTLS      bool
	Token            string
	Cookie           *http.Cookie
	DeviceID         string
	E2EEKey          []byte
	GatewayPubKey    string
	HostHeader       string
	OriginHeader     string
	AcceptLanguage   string
	ForwardedHeaders map[string]string
}

// NewClient constructs a Client for baseURL.
func NewClient(baseURL string, insecureTLS bool) *Client {
	tr := &http.Transport{}
	if insecureTLS {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &Client{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		InsecureTLS: insecureTLS,
		HTTPClient: &http.Client{
			Transport: tr,
			Timeout:   15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		ForwardedHeaders: make(map[string]string),
	}
}

// Clone creates an independent copy of Client sharing no mutable header map.
func (c *Client) Clone() *Client {
	cp := *c
	cp.ForwardedHeaders = make(map[string]string, len(c.ForwardedHeaders))
	for k, v := range c.ForwardedHeaders {
		cp.ForwardedHeaders[k] = v
	}
	if c.E2EEKey != nil {
		cp.E2EEKey = append([]byte(nil), c.E2EEKey...)
	}
	return &cp
}

// Do executes a raw HTTP request with the Client's configured Auth, Host, Origin,
// Accept-Language, Cookie, and Forwarded headers.
func (c *Client) Do(method, path string, body []byte, headers map[string]string) (*http.Response, []byte, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	target := path
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		if !strings.HasPrefix(target, "/") {
			target = "/" + target
		}
		target = c.BaseURL + target
	}
	req, err := http.NewRequest(method, target, bodyReader)
	if err != nil {
		return nil, nil, err
	}
	if c.HostHeader != "" {
		req.Host = c.HostHeader
	}
	if c.OriginHeader != "" {
		req.Header.Set("Origin", c.OriginHeader)
	}
	if c.AcceptLanguage != "" {
		req.Header.Set("Accept-Language", c.AcceptLanguage)
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if c.Cookie != nil {
		req.AddCookie(c.Cookie)
	}
	for k, v := range c.ForwardedHeaders {
		req.Header.Set(k, v)
	}
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	return resp, respBody, err
}

// DoJSON sends an optional JSON request body and optionally unmarshals the JSON response into out.
func (c *Client) DoJSON(method, path string, reqBody any, out any, extraHeaders ...map[string]string) (int, []byte, error) {
	var raw []byte
	hdr := map[string]string{}
	if reqBody != nil {
		switch b := reqBody.(type) {
		case []byte:
			raw = b
		case string:
			raw = []byte(b)
		default:
			var err error
			raw, err = json.Marshal(reqBody)
			if err != nil {
				return 0, nil, err
			}
		}
		hdr["Content-Type"] = "application/json"
	}
	for _, h := range extraHeaders {
		for k, v := range h {
			hdr[k] = v
		}
	}
	resp, respBody, err := c.Do(method, path, raw, hdr)
	if err != nil {
		return 0, nil, err
	}
	if out != nil && len(respBody) > 0 {
		_ = json.Unmarshal(respBody, out)
	}
	return resp.StatusCode, respBody, nil
}

// PairViaSessionAndCode creates a pairing session using adminToken and pairs the client.
func (c *Client) PairViaSessionAndCode(t *testing.T, adminToken, name, platform string, withE2EE bool) auth.PairResponse {
	t.Helper()
	var sess struct {
		Code string `json:"code"`
	}
	status, body, err := c.DoJSON(http.MethodPost, "/api/v1/auth/session", nil, &sess, map[string]string{
		"Authorization": "Bearer " + adminToken,
	})
	if err != nil || status != http.StatusOK || sess.Code == "" {
		t.Fatalf("POST /api/v1/auth/session failed: status=%d err=%v body=%s", status, err, string(body))
	}
	pr, err := c.PairDirect(sess.Code, name, platform, withE2EE)
	if err != nil {
		t.Fatalf("PairDirect failed: %v", err)
	}
	return pr
}

// PairDirect pairs via POST /api/v1/auth/pair and stores Token, Cookie, DeviceID, and E2EEKey.
func (c *Client) PairDirect(code, name, platform string, withE2EE bool) (auth.PairResponse, error) {
	var clientID *e2ee.Identity
	var err error
	req := auth.PairRequest{
		PairingCode: code,
		DeviceName:  name,
		Platform:    platform,
		DeviceKey:   "devkey-" + randomHex(6),
	}
	if withE2EE {
		clientID, err = e2ee.GenerateIdentity()
		if err != nil {
			return auth.PairResponse{}, err
		}
		req.E2EEPubKey = clientID.PublicKeyB64()
	}
	raw, _ := json.Marshal(req)
	resp, body, err := c.Do(http.MethodPost, "/api/v1/auth/pair", raw, map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "",
	})
	if err != nil {
		return auth.PairResponse{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return auth.PairResponse{}, fmt.Errorf("pair failed HTTP %d: %s", resp.StatusCode, string(body))
	}
	var pr auth.PairResponse
	if err := json.Unmarshal(body, &pr); err != nil {
		return auth.PairResponse{}, err
	}
	c.Token = pr.DeviceToken
	c.DeviceID = pr.DeviceID
	c.GatewayPubKey = pr.E2EEGatewayPub
	for _, ck := range resp.Cookies() {
		if ck.Name == auth.DeviceCookieName {
			c.Cookie = ck
		}
	}
	if withE2EE && clientID != nil && pr.E2EEGatewayPub != "" && pr.E2EESalt != "" {
		shared, err := clientID.ECDH(pr.E2EEGatewayPub)
		if err != nil {
			return pr, err
		}
		salt, err := e2ee.DecodeBase64Flexible(pr.E2EESalt)
		if err != nil {
			return pr, err
		}
		c.E2EEKey = e2ee.DeriveDeviceKey(shared, salt, pr.DeviceID)
	}
	return pr, nil
}

// PairEncrypted pairs via POST /api/v1/e2ee/pair (relay-compatible zero-knowledge pairing).
func (c *Client) PairEncrypted(code, name, platform, gatewayPubB64 string) (auth.PairResponse, error) {
	if gatewayPubB64 == "" {
		var hz struct {
			E2EEPub string `json:"e2ee_pub"`
		}
		status, body, err := c.DoJSON(http.MethodGet, "/healthz", nil, &hz, map[string]string{"Authorization": ""})
		if err != nil || status != http.StatusOK || hz.E2EEPub == "" {
			return auth.PairResponse{}, fmt.Errorf("fetch /healthz e2ee_pub failed: status=%d err=%v body=%s", status, err, string(body))
		}
		gatewayPubB64 = hz.E2EEPub
	}

	clientID, err := e2ee.GenerateIdentity()
	if err != nil {
		return auth.PairResponse{}, err
	}
	clientPub := clientID.PublicKeyB64()
	shared, err := clientID.ECDH(gatewayPubB64)
	if err != nil {
		return auth.PairResponse{}, err
	}
	pairKey := e2ee.DerivePairKey(shared, clientPub, gatewayPubB64)

	pairReq := auth.PairRequest{
		PairingCode: code,
		DeviceName:  name,
		Platform:    platform,
		DeviceKey:   "devkey-" + randomHex(6),
		E2EEPubKey:  clientPub,
	}
	plainReq, _ := json.Marshal(pairReq)
	encReq, err := e2ee.Encrypt(pairKey, plainReq, e2ee.PairFrameAAD(clientPub, "c2s"))
	if err != nil {
		return auth.PairResponse{}, err
	}
	envBody, _ := json.Marshal(e2ee.EncryptedPairEnvelope{
		ClientPub:  clientPub,
		Ciphertext: base64.StdEncoding.EncodeToString(encReq),
	})

	resp, respBody, err := c.Do(http.MethodPost, "/api/v1/e2ee/pair", envBody, map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "",
	})
	if err != nil {
		return auth.PairResponse{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return auth.PairResponse{}, fmt.Errorf("e2ee pair failed HTTP %d: %s", resp.StatusCode, string(respBody))
	}
	var outEnv struct {
		Ciphertext string `json:"ciphertext"`
	}
	if err := json.Unmarshal(respBody, &outEnv); err != nil {
		return auth.PairResponse{}, err
	}
	encResp, err := e2ee.DecodeBase64Flexible(outEnv.Ciphertext)
	if err != nil {
		return auth.PairResponse{}, err
	}
	plainResp, err := e2ee.Decrypt(pairKey, encResp, e2ee.PairFrameAAD(clientPub, "s2c"))
	if err != nil {
		return auth.PairResponse{}, err
	}
	var wrapped struct {
		Status int               `json:"status"`
		Body   auth.PairResponse `json:"body"`
	}
	if err := json.Unmarshal(plainResp, &wrapped); err != nil {
		return auth.PairResponse{}, err
	}
	if wrapped.Status != http.StatusOK {
		return wrapped.Body, fmt.Errorf("inner encrypted pair returned HTTP %d: %s", wrapped.Status, string(plainResp))
	}
	pr := wrapped.Body
	c.Token = pr.DeviceToken
	c.DeviceID = pr.DeviceID
	c.GatewayPubKey = gatewayPubB64
	if pr.E2EESalt != "" {
		salt, err := e2ee.DecodeBase64Flexible(pr.E2EESalt)
		if err != nil {
			return pr, err
		}
		c.E2EEKey = e2ee.DeriveDeviceKey(shared, salt, pr.DeviceID)
	}
	return pr, nil
}

// DoE2EE sends an encrypted inner HTTP request through POST /api/v1/e2ee/rpc.
func (c *Client) DoE2EE(method, path string, headers map[string]string, body []byte, useBin2, useFlate bool) (int, http.Header, []byte, error) {
	if len(c.E2EEKey) != e2ee.KeySize || c.DeviceID == "" {
		return 0, nil, nil, fmt.Errorf("client is missing E2EEKey or DeviceID")
	}
	innerHdr := make(map[string]string, len(headers)+1)
	if c.Token != "" {
		innerHdr["Authorization"] = "Bearer " + c.Token
	}
	if c.AcceptLanguage != "" {
		innerHdr["Accept-Language"] = c.AcceptLanguage
	}
	for k, v := range headers {
		innerHdr[k] = v
	}

	tsMs := time.Now().UnixMilli()
	reqID := randomHex(12)

	var plainReq []byte
	if useBin2 {
		meta := e2ee.InnerHTTPReqMeta{
			Method:  method,
			Path:    path,
			Headers: innerHdr,
			TSMs:    tsMs,
			ReqID:   reqID,
		}
		metaBytes, _ := json.Marshal(meta)
		var buf bytes.Buffer
		buf.WriteByte(e2ee.FrameTypeBinRaw)
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(metaBytes)))
		buf.Write(lenBuf[:])
		buf.Write(metaBytes)
		buf.Write(body)
		plainReq = buf.Bytes()
	} else {
		inner := e2ee.InnerHTTPRequest{
			Method:  method,
			Path:    path,
			Headers: innerHdr,
			TSMs:    tsMs,
			ReqID:   reqID,
		}
		if len(body) > 0 {
			inner.BodyB64 = base64.StdEncoding.EncodeToString(body)
		}
		var err error
		plainReq, err = json.Marshal(inner)
		if err != nil {
			return 0, nil, nil, err
		}
	}

	encReq, err := e2ee.Encrypt(c.E2EEKey, plainReq, e2ee.FrameAAD(c.DeviceID, "c2s"))
	if err != nil {
		return 0, nil, nil, err
	}

	outerHdr := map[string]string{
		e2ee.HeaderDeviceID: c.DeviceID,
		"Content-Type":      "application/octet-stream",
		"Authorization":     "",
	}
	if useBin2 {
		if useFlate {
			outerHdr[e2ee.HeaderAcceptEnc] = "bin2,flate"
		} else {
			outerHdr[e2ee.HeaderAcceptEnc] = "bin2"
		}
	}

	resp, respBytes, err := c.Do(http.MethodPost, "/api/v1/e2ee/rpc", encReq, outerHdr)
	if err != nil {
		return 0, nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, resp.Header, respBytes, fmt.Errorf("outer e2ee/rpc HTTP %d: %s", resp.StatusCode, string(respBytes))
	}

	plainResp, err := e2ee.Decrypt(c.E2EEKey, respBytes, e2ee.FrameAAD(c.DeviceID, "s2c"))
	if err != nil {
		return 0, resp.Header, nil, fmt.Errorf("decrypt e2ee response: %w", err)
	}
	if len(plainResp) > 0 && (plainResp[0] == e2ee.FrameTypeBinRaw || plainResp[0] == e2ee.FrameTypeBinFlate) {
		unpacked := plainResp[1:]
		if plainResp[0] == e2ee.FrameTypeBinFlate {
			fr := flate.NewReader(bytes.NewReader(unpacked))
			var decErr error
			unpacked, decErr = io.ReadAll(fr)
			_ = fr.Close()
			if decErr != nil {
				return 0, resp.Header, nil, decErr
			}
		}
		if len(unpacked) < 4 {
			return 0, resp.Header, nil, fmt.Errorf("truncated bin2 response")
		}
		metaLen := binary.BigEndian.Uint32(unpacked[:4])
		if uint64(len(unpacked)) < 4+uint64(metaLen) {
			return 0, resp.Header, nil, fmt.Errorf("truncated bin2 metadata (need %d, got %d)", 4+uint64(metaLen), len(unpacked))
		}
		var meta e2ee.InnerHTTPMeta
		if err := json.Unmarshal(unpacked[4:4+metaLen], &meta); err != nil {
			return 0, resp.Header, nil, err
		}
		h := make(http.Header)
		for k, v := range meta.Headers {
			h.Set(k, v)
		}
		return meta.Status, h, unpacked[4+metaLen:], nil
	}

	var innerResp e2ee.InnerHTTPResponse
	if err := json.Unmarshal(plainResp, &innerResp); err != nil {
		return 0, resp.Header, nil, err
	}
	var outBody []byte
	if innerResp.BodyB64 != "" {
		outBody, err = base64.StdEncoding.DecodeString(innerResp.BodyB64)
		if err != nil {
			return 0, resp.Header, nil, err
		}
	}
	h := make(http.Header)
	for k, v := range innerResp.Headers {
		h.Set(k, v)
	}
	return innerResp.Status, h, outBody, nil
}

// DialWS connects a direct WebSocket to path using the Client's auth/origin/language/forwarded headers.
func (c *Client) DialWS(path string, subprotocols []string, extraHeaders map[string]string) (*websocket.Conn, *http.Response, error) {
	wsBase := strings.Replace(c.BaseURL, "https://", "wss://", 1)
	wsBase = strings.Replace(wsBase, "http://", "ws://", 1)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	hdr := make(http.Header)
	if c.HostHeader != "" {
		hdr.Set("Host", c.HostHeader)
	}
	if c.OriginHeader != "" {
		hdr.Set("Origin", c.OriginHeader)
	}
	if c.AcceptLanguage != "" {
		hdr.Set("Accept-Language", c.AcceptLanguage)
	}
	if c.Token != "" {
		hdr.Set("Authorization", "Bearer "+c.Token)
	}
	if c.Cookie != nil {
		hdr.Add("Cookie", c.Cookie.String())
	}
	for k, v := range c.ForwardedHeaders {
		hdr.Set(k, v)
	}
	for k, v := range extraHeaders {
		if v == "" {
			hdr.Del(k)
		} else {
			hdr.Set(k, v)
		}
	}
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		Subprotocols:     subprotocols,
	}
	if c.InsecureTLS {
		dialer.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return dialer.Dial(wsBase+path, hdr)
}

// E2EEWSConn wraps an encrypted WebSocket tunnel over /api/v1/e2ee/ws.
type E2EEWSConn struct {
	conn     *websocket.Conn
	deviceID string
	key      []byte
	useSeq   bool
	c2sSeq   uint64
	s2cSeq   uint64
	writeMu  sync.Mutex
	readMu   sync.Mutex
}

// DialE2EEWS connects to /api/v1/e2ee/ws?d=<deviceID> and sends encrypted Frame 0 (WSOpenFrame).
func (c *Client) DialE2EEWS(path string, extraHeaders map[string]string, useSeq, useFlate bool) (*E2EEWSConn, *http.Response, error) {
	if len(c.E2EEKey) != e2ee.KeySize || c.DeviceID == "" {
		return nil, nil, fmt.Errorf("client is missing E2EEKey or DeviceID")
	}
	outerPath := "/api/v1/e2ee/ws?d=" + url.QueryEscape(c.DeviceID)
	conn, resp, err := c.DialWS(outerPath, nil, map[string]string{"Authorization": ""})
	if err != nil {
		return nil, resp, err
	}

	openHdr := make(map[string]string)
	if c.Token != "" {
		openHdr["Authorization"] = "Bearer " + c.Token
	}
	if c.AcceptLanguage != "" {
		openHdr["Accept-Language"] = c.AcceptLanguage
	}
	for k, v := range extraHeaders {
		openHdr[k] = v
	}
	openFrame := e2ee.WSOpenFrame{
		Path:    path,
		Headers: openHdr,
		TSMs:    time.Now().UnixMilli(),
		ReqID:   randomHex(12),
	}
	if useFlate {
		openFrame.Enc = "flate"
	}
	if useSeq {
		openFrame.Seq = "v1"
	}
	rawOpen, _ := json.Marshal(openFrame)
	encOpen, err := e2ee.Encrypt(c.E2EEKey, rawOpen, e2ee.FrameAAD(c.DeviceID, "ws-open"))
	if err != nil {
		_ = conn.Close()
		return nil, resp, err
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, encOpen); err != nil {
		_ = conn.Close()
		return nil, resp, err
	}

	return &E2EEWSConn{
		conn:     conn,
		deviceID: c.DeviceID,
		key:      append([]byte(nil), c.E2EEKey...),
		useSeq:   useSeq,
	}, resp, nil
}

// WriteMessage encrypts an inner WebSocket message (TextMessage or BinaryMessage) and sends it.
func (w *E2EEWSConn) WriteMessage(msgType int, payload []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	plain := make([]byte, 1+len(payload))
	plain[0] = byte(msgType)
	copy(plain[1:], payload)
	aad := e2ee.FrameAAD(w.deviceID, "ws-c2s")
	if w.useSeq {
		aad = e2ee.FrameSeqAAD(w.deviceID, "ws-c2s", w.c2sSeq)
		w.c2sSeq++
	}
	enc, err := e2ee.Encrypt(w.key, plain, aad)
	if err != nil {
		return err
	}
	return w.conn.WriteMessage(websocket.BinaryMessage, enc)
}

// ReadMessage reads and decrypts the next inner WebSocket message, handling flate decompression.
func (w *E2EEWSConn) ReadMessage() (int, []byte, error) {
	w.readMu.Lock()
	defer w.readMu.Unlock()
	mt, enc, err := w.conn.ReadMessage()
	if err != nil {
		return 0, nil, err
	}
	if mt != websocket.BinaryMessage {
		return mt, enc, nil
	}
	aad := e2ee.FrameAAD(w.deviceID, "ws-s2c")
	if w.useSeq {
		aad = e2ee.FrameSeqAAD(w.deviceID, "ws-s2c", w.s2cSeq)
		w.s2cSeq++
	}
	plain, err := e2ee.Decrypt(w.key, enc, aad)
	if err != nil {
		return 0, nil, err
	}
	if len(plain) < 1 {
		return 0, nil, fmt.Errorf("empty decrypted ws frame")
	}
	innerType := int(plain[0] & 0x7f)
	body := plain[1:]
	if plain[0]&0x80 != 0 {
		fr := flate.NewReader(bytes.NewReader(body))
		body, err = io.ReadAll(fr)
		_ = fr.Close()
		if err != nil {
			return 0, nil, err
		}
	}
	return innerType, body, nil
}

// Close closes the underlying WebSocket connection.
func (w *E2EEWSConn) Close() error {
	return w.conn.Close()
}
