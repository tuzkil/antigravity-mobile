package hub

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"antigravity-mobile/internal/auth"
	"antigravity-mobile/internal/proxy"

	"github.com/gorilla/websocket"
)

const (
	hubRoutesFilename     = "hub_routes.json"
	cloneJobTTL           = 1 * time.Hour
	routeFlushDelay       = 1 * time.Second
	deviceFocusTTL        = 2 * time.Hour
	maxTrackedDeviceFocus = 1024
)

type persistedRoutes struct {
	Cascades    map[string]string `json:"cascades,omitempty"`
	Terminals   map[string]string `json:"terminals,omitempty"`
	Sidecars    map[string]string `json:"sidecars,omitempty"`
	Automations map[string]string `json:"automations,omitempty"`
}

type nodeTrajSnapshot struct {
	nodeName  string
	summaries map[string]map[string]any
	updatedAt time.Time
}

type nodeProjSnapshot struct {
	nodeName  string
	items     []proxy.ProjectItem
	updatedAt time.Time
}

type cloneJobEntry struct {
	nodeID    string
	createdAt time.Time
}

type deviceFocusEntry struct {
	nodeID    string
	cascadeID string
	updatedAt time.Time
}

type taskMetaEntry struct {
	nodeID         string
	conversationID string
	logURI         string
}

// hubExtensions encapsulates pluggable Layer-2 Hub state: persisted route indices,
// offline trajectory/project snapshots, clone job tracking, and terminal/sidecar/automation maps.
type hubExtensions struct {
	hub        *Hub
	routesPath string

	mu                sync.RWMutex
	trajCache         map[string]nodeTrajSnapshot
	projCache         map[string]nodeProjSnapshot
	terminalIndex     map[string]string
	sidecarIndex      map[string]string
	automationIndex   map[string]string
	cloneJobs         map[string]cloneJobEntry
	cascadeWorkspaces map[string][]string
	taskMeta          map[string]taskMetaEntry

	regFails *authFailTracker

	focusMu     sync.RWMutex
	deviceFocus map[string]deviceFocusEntry

	persistMu  sync.Mutex
	writeMu    sync.Mutex
	dirty      bool
	flushTimer *time.Timer
}

func newHubExtensions(h *Hub, dataDir string) *hubExtensions {
	routesPath := ""
	if strings.TrimSpace(dataDir) != "" {
		routesPath = filepath.Join(dataDir, hubRoutesFilename)
	}
	ext := &hubExtensions{
		hub:               h,
		routesPath:        routesPath,
		trajCache:         make(map[string]nodeTrajSnapshot),
		projCache:         make(map[string]nodeProjSnapshot),
		terminalIndex:     make(map[string]string),
		sidecarIndex:      make(map[string]string),
		automationIndex:   make(map[string]string),
		cloneJobs:         make(map[string]cloneJobEntry),
		cascadeWorkspaces: make(map[string][]string),
		taskMeta:          make(map[string]taskMetaEntry),
		regFails:          newAuthFailTracker(authFailWindow, authFailMaxAttempts),
		deviceFocus:       make(map[string]deviceFocusEntry),
	}
	ext.loadRoutes()
	return ext
}

// EncodeNodePath appends a reversible " [<nodeID>]" tag onto colliding workspace/project paths
// across multiple nodes without breaking non-Hub single-node callers.
func EncodeNodePath(nodeID, rawPath string) string {
	nodeID = strings.TrimSpace(nodeID)
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" || nodeID == "" || nodeID == LocalNodeID {
		return rawPath
	}
	suffix := " [" + nodeID + "]"
	if strings.HasSuffix(rawPath, suffix) {
		return rawPath
	}
	return rawPath + suffix
}

// DecodeNodePath strips a trailing " [<nodeID>]" marker appended by EncodeNodePath.
func DecodeNodePath(raw string) (nodeID string, cleanPath string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasSuffix(trimmed, "]") {
		return "", raw, false
	}
	idx := strings.LastIndex(trimmed, " [")
	if idx <= 0 {
		return "", raw, false
	}
	nid := strings.TrimSpace(trimmed[idx+2 : len(trimmed)-1])
	if nid == "" || strings.ContainsAny(nid, "[]/\\ \t\r\n") {
		return "", raw, false
	}
	return nid, strings.TrimSpace(trimmed[:idx]), true
}

// decodeNodePathForRequest resolves a trailing " [<tag>]" path suffix without stripping
// literal directory tags on single local Hubs or when an explicit node target is already set
// and <tag> does not correspond to a known/registered node ID.
func (h *Hub) decodeNodePathForRequest(raw string, explicitNodeSet bool) (nodeID string, cleanPath string, ok bool) {
	nid, clean, matched := DecodeNodePath(raw)
	if !matched {
		return "", raw, false
	}
	if h == nil || strings.EqualFold(nid, LocalNodeID) {
		return nid, clean, true
	}
	if _, exists := h.findNodeByID(nid); exists {
		return nid, clean, true
	}
	if !explicitNodeSet && h.isMultiNode() {
		return nid, clean, true
	}
	return "", raw, false
}

func prefixOfflineNode(nodeName, orig string) string {
	nodeName = strings.TrimSpace(nodeName)
	orig = strings.TrimSpace(orig)
	if nodeName == "" {
		return "[离线] " + orig
	}
	prefix := "[" + nodeName + "·离线] "
	if strings.HasPrefix(orig, prefix) {
		return orig
	}
	return prefix + orig
}

func cloneJSONValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[k] = cloneJSONValue(val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, val := range tv {
			out[i] = cloneJSONValue(val)
		}
		return out
	default:
		return v
	}
}

func cloneSummaryMap(src map[string]map[string]any) map[string]map[string]any {
	out := make(map[string]map[string]any, len(src))
	for k, v := range src {
		if v == nil {
			continue
		}
		if cm, ok := cloneJSONValue(v).(map[string]any); ok {
			out[k] = cm
		}
	}
	return out
}

func (e *hubExtensions) loadRoutes() {
	if e == nil || e.routesPath == "" {
		return
	}
	raw, err := os.ReadFile(e.routesPath)
	if err != nil || len(raw) == 0 {
		return
	}
	var pr persistedRoutes
	if json.Unmarshal(raw, &pr) != nil {
		return
	}
	if len(pr.Cascades) > 0 {
		e.hub.indexMu.Lock()
		for cid, nid := range pr.Cascades {
			if cid != "" && nid != "" {
				e.hub.cascadeIndex[cid] = nid
			}
		}
		e.hub.indexMu.Unlock()
	}
	e.mu.Lock()
	for k, v := range pr.Terminals {
		if k != "" && v != "" {
			e.terminalIndex[k] = v
		}
	}
	for k, v := range pr.Sidecars {
		if k != "" && v != "" {
			e.sidecarIndex[k] = v
		}
	}
	for k, v := range pr.Automations {
		if k != "" && v != "" {
			e.automationIndex[k] = v
		}
	}
	e.mu.Unlock()
}

func (e *hubExtensions) markRoutesDirty() {
	if e == nil || e.routesPath == "" {
		return
	}
	e.persistMu.Lock()
	defer e.persistMu.Unlock()
	e.dirty = true
	if e.flushTimer != nil {
		return
	}
	e.flushTimer = time.AfterFunc(routeFlushDelay, func() {
		e.flushRoutes()
	})
}

func (e *hubExtensions) flushRoutes() {
	if e == nil || e.routesPath == "" {
		return
	}
	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	e.persistMu.Lock()
	if e.flushTimer != nil {
		e.flushTimer.Stop()
		e.flushTimer = nil
	}
	if !e.dirty {
		e.persistMu.Unlock()
		return
	}
	e.dirty = false
	e.persistMu.Unlock()

	var pr persistedRoutes
	e.hub.indexMu.RLock()
	pr.Cascades = make(map[string]string, len(e.hub.cascadeIndex))
	for k, v := range e.hub.cascadeIndex {
		pr.Cascades[k] = v
	}
	e.hub.indexMu.RUnlock()

	e.mu.RLock()
	pr.Terminals = make(map[string]string, len(e.terminalIndex))
	for k, v := range e.terminalIndex {
		pr.Terminals[k] = v
	}
	pr.Sidecars = make(map[string]string, len(e.sidecarIndex))
	for k, v := range e.sidecarIndex {
		pr.Sidecars[k] = v
	}
	pr.Automations = make(map[string]string, len(e.automationIndex))
	for k, v := range e.automationIndex {
		pr.Automations[k] = v
	}
	e.mu.RUnlock()

	dir := filepath.Dir(e.routesPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	data, err := json.MarshalIndent(pr, "", "  ")
	if err != nil {
		return
	}
	tmpFile, err := os.CreateTemp(dir, ".hub_routes.*.tmp")
	if err != nil {
		return
	}
	tmpName := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return
	}
	if err := tmpFile.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpName, e.routesPath); err == nil {
		cleanupTmp = false
	}
}

func (e *hubExtensions) recordTrajectories(nodeID, nodeName string, summaries map[string]map[string]any) {
	if e == nil || nodeID == "" {
		return
	}
	e.mu.Lock()
	e.trajCache[nodeID] = nodeTrajSnapshot{
		nodeName:  nodeName,
		summaries: cloneSummaryMap(summaries),
		updatedAt: time.Now(),
	}
	e.mu.Unlock()
}

func (e *hubExtensions) offlineTrajectories(nodeID string) (string, map[string]map[string]any, bool) {
	if e == nil || nodeID == "" {
		return "", nil, false
	}
	e.mu.RLock()
	snap, ok := e.trajCache[nodeID]
	e.mu.RUnlock()
	if !ok || len(snap.summaries) == 0 {
		return "", nil, false
	}
	return snap.nodeName, cloneSummaryMap(snap.summaries), true
}

func (e *hubExtensions) recordProjects(nodeID, nodeName string, items []proxy.ProjectItem) {
	if e == nil || nodeID == "" {
		return
	}
	copied := append([]proxy.ProjectItem(nil), items...)
	e.mu.Lock()
	e.projCache[nodeID] = nodeProjSnapshot{
		nodeName:  nodeName,
		items:     copied,
		updatedAt: time.Now(),
	}
	e.mu.Unlock()
}

func (e *hubExtensions) offlineProjects(nodeID string) (string, []proxy.ProjectItem, bool) {
	if e == nil || nodeID == "" {
		return "", nil, false
	}
	e.mu.RLock()
	snap, ok := e.projCache[nodeID]
	e.mu.RUnlock()
	if !ok || len(snap.items) == 0 {
		return "", nil, false
	}
	return snap.nodeName, append([]proxy.ProjectItem(nil), snap.items...), true
}

func (e *hubExtensions) indexTerminal(termID, nodeID string) {
	if e == nil || termID == "" || nodeID == "" {
		return
	}
	e.mu.Lock()
	e.terminalIndex[termID] = nodeID
	e.mu.Unlock()
	e.markRoutesDirty()
}

func (e *hubExtensions) lookupTerminal(termID string) (string, bool) {
	if e == nil || termID == "" {
		return "", false
	}
	e.mu.RLock()
	nid, ok := e.terminalIndex[termID]
	e.mu.RUnlock()
	return nid, ok
}

func (e *hubExtensions) indexSidecar(sidecarID, nodeID string) {
	if e == nil || sidecarID == "" || nodeID == "" {
		return
	}
	e.mu.Lock()
	e.sidecarIndex[sidecarID] = nodeID
	e.mu.Unlock()
	e.markRoutesDirty()
}

func (e *hubExtensions) lookupSidecar(sidecarID string) (string, bool) {
	if e == nil || sidecarID == "" {
		return "", false
	}
	e.mu.RLock()
	nid, ok := e.sidecarIndex[sidecarID]
	e.mu.RUnlock()
	return nid, ok
}

func (e *hubExtensions) indexAutomation(autoID, nodeID string) {
	if e == nil || autoID == "" || nodeID == "" {
		return
	}
	e.mu.Lock()
	e.automationIndex[autoID] = nodeID
	e.mu.Unlock()
	e.markRoutesDirty()
}

func (e *hubExtensions) lookupAutomation(autoID string) (string, bool) {
	if e == nil || autoID == "" {
		return "", false
	}
	e.mu.RLock()
	nid, ok := e.automationIndex[autoID]
	e.mu.RUnlock()
	return nid, ok
}

func (e *hubExtensions) recordCloneJob(jobID, nodeID string) {
	if e == nil || jobID == "" || nodeID == "" {
		return
	}
	now := time.Now()
	e.mu.Lock()
	for id, entry := range e.cloneJobs {
		if now.Sub(entry.createdAt) > cloneJobTTL {
			delete(e.cloneJobs, id)
		}
	}
	e.cloneJobs[jobID] = cloneJobEntry{nodeID: nodeID, createdAt: now}
	e.mu.Unlock()
}

func (e *hubExtensions) lookupCloneJob(jobID string) (string, bool) {
	if e == nil || jobID == "" {
		return "", false
	}
	now := time.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	entry, ok := e.cloneJobs[jobID]
	if !ok {
		return "", false
	}
	if now.Sub(entry.createdAt) > cloneJobTTL {
		delete(e.cloneJobs, jobID)
		return "", false
	}
	return entry.nodeID, true
}

// =========================================================================
// Default Target Policies & ReadOnly / DenyPaths Enforcement
// =========================================================================

func (h *Hub) isNodeHealthy(nodeID string) bool {
	if nodeID == LocalNodeID {
		return !h.opts.Headless && h.localLSHealthy()
	}
	h.stateMu.RLock()
	st, ok := h.nodeStates[nodeID]
	h.stateMu.RUnlock()
	return ok && st.Enabled && st.Online
}

func (h *Hub) pickTargetForAction(write bool) (NodeConfig, bool) {
	if f := h.store.ActiveFilter(); f != "" {
		if strings.EqualFold(f, LocalNodeID) || strings.EqualFold(f, h.localNodeDisplayName()) {
			if !h.opts.Headless {
				return NodeConfig{}, false
			}
		} else if n, ok := h.store.GetNode(f); ok && n.Enabled {
			return n, true
		}
	}
	pref := strings.TrimSpace(h.opts.ReadOnlyDefault)
	if write {
		pref = strings.TrimSpace(h.opts.WriteDefault)
	}
	if pref != "" {
		if strings.EqualFold(pref, LocalNodeID) && !h.opts.Headless && h.localLSHealthy() {
			return NodeConfig{}, false
		}
		if n, ok := h.store.GetNode(pref); ok && n.Enabled && (!write || !n.ReadOnly) {
			return n, true
		}
	}
	if write {
		if n, useRemote, ok := h.pickWritableFallbackTarget(); ok {
			return n, useRemote
		}
	}
	return h.pickDefaultTarget()
}

func (h *Hub) pickWritableFallbackTarget() (NodeConfig, bool, bool) {
	if !h.opts.Headless && h.localLSHealthy() {
		return NodeConfig{}, false, true
	}
	nodes := h.filteredRemoteNodes()
	h.stateMu.RLock()
	defer h.stateMu.RUnlock()
	for _, n := range nodes {
		if n.ReadOnly {
			continue
		}
		if st, ok := h.nodeStates[n.ID]; ok && st.Online && st.LSHealthy {
			return n, true, true
		}
	}
	for _, n := range nodes {
		if n.ReadOnly {
			continue
		}
		if st, ok := h.nodeStates[n.ID]; ok && st.Online {
			return n, true, true
		}
	}
	if h.opts.Headless {
		for _, n := range nodes {
			if !n.ReadOnly {
				return n, true, true
			}
		}
	}
	return NodeConfig{}, false, false
}

func (h *Hub) checkNodePolicy(node NodeConfig, write bool, candidatePaths ...string) error {
	if write && node.ReadOnly {
		return fmt.Errorf("node %s is configured as read-only", node.Name)
	}
	if len(node.DenyPaths) == 0 {
		return nil
	}
	for _, raw := range candidatePaths {
		norm := normalizePolicyPath(raw)
		if norm == "" {
			continue
		}
		for _, deny := range node.DenyPaths {
			dn := normalizePolicyPath(deny)
			if dn == "" {
				continue
			}
			if norm == dn || strings.HasPrefix(norm, dn+"/") {
				return fmt.Errorf("path access denied by node policy on %s", node.Name)
			}
		}
	}
	return nil
}

func normalizePolicyPath(raw string) string {
	_, clean, ok := DecodeNodePath(raw)
	if ok {
		raw = clean
	}
	stripped, _, _ := StripNodeHintFromURI(raw)
	s := strings.TrimSpace(stripped)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(s), "file://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			s = u.Path
		}
	}
	s = strings.ReplaceAll(s, "\\", "/")
	s = path.Clean(s)
	if len(s) > 1 {
		s = strings.TrimRight(s, "/")
	}
	return s
}

// =========================================================================
// Tunnel-Aware Cascade Probing & Hidden Subagent Probing
// =========================================================================

func (h *Hub) isTunnelNode(node NodeConfig) bool {
	return strings.EqualFold(strings.TrimSpace(node.Transport), TransportTunnel) || isTunnelTargetRef(node.BaseURL)
}

func (h *Hub) cascadeProbeClientAndTimeout(node NodeConfig, lanTimeout time.Duration) (*http.Client, time.Duration, bool) {
	if h.isTunnelNode(node) {
		if h.tunnels == nil || !h.tunnels.IsConnected(node.ID) {
			return nil, 0, false
		}
		timeout := 5 * time.Second
		if t := 4 * h.probeTimeout; t > timeout {
			timeout = t
		}
		if t := 3 * h.listTimeout; t > timeout {
			timeout = t
		}
		client := h.rpcClient
		if client == nil {
			client = h.listClient
		}
		return client, timeout, true
	}
	client := h.rpcClient
	if client == nil {
		client = h.probeClient
	}
	return client, lanTimeout, true
}

func (h *Hub) probeLocalCascade(ctx context.Context, local http.Handler, cascadeID string) bool {
	if h.opts.Headless || local == nil || strings.TrimSpace(cascadeID) == "" {
		return false
	}
	cid := strings.TrimSpace(cascadeID)

	// 1. Check GetAllCascadeTrajectories trajectorySummaries[cid].
	listReq := httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories", strings.NewReader(`{}`)).WithContext(ctx)
	listReq.Header.Set("Content-Type", "application/json")
	listReq.Header.Set(HeaderHubForwarded, "1")
	listRec := httptest.NewRecorder()
	local.ServeHTTP(listRec, listReq)
	if listRec.Code == http.StatusOK {
		var env struct {
			TrajectorySummaries map[string]map[string]any `json:"trajectorySummaries"`
		}
		if json.Unmarshal(listRec.Body.Bytes(), &env) == nil && env.TrajectorySummaries != nil {
			if _, ok := env.TrajectorySummaries[cid]; ok {
				return true
			}
		}
	}

	// 2. Check GetCascadeTrajectory for hidden local subagents (require explicit trajectory payload
	// so stub localMux handlers that return {"source":"local-hub"} do not false-positive).
	reqBody, _ := json.Marshal(map[string]any{"cascadeId": cid})
	getReq := httptest.NewRequest(http.MethodPost, "/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory", bytes.NewReader(reqBody)).WithContext(ctx)
	getReq.Header.Set("Content-Type", "application/json")
	getReq.Header.Set(HeaderHubForwarded, "1")
	getRec := httptest.NewRecorder()
	local.ServeHTTP(getRec, getReq)
	if getRec.Code == http.StatusOK && len(bytes.TrimSpace(getRec.Body.Bytes())) > 2 {
		var parsed map[string]any
		if json.Unmarshal(getRec.Body.Bytes(), &parsed) == nil && parsed["trajectory"] != nil {
			return true
		}
	}
	return false
}

// probeHiddenCascadeNode queries online remote nodes concurrently for an individual
// trajectory ID that may be a hidden subagent absent from GetAllCascadeTrajectories.
func (h *Hub) probeHiddenCascadeNode(ctx context.Context, cascadeID string) (string, bool) {
	cid := strings.TrimSpace(cascadeID)
	if cid == "" {
		return "", false
	}
	nodes := h.filteredRemoteNodes()
	if len(nodes) == 0 {
		return "", false
	}
	reqBody, _ := json.Marshal(map[string]any{"cascadeId": cid})

	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	hitCh := make(chan string, 1)
	var wg sync.WaitGroup
	for _, n := range nodes {
		if !n.Enabled {
			continue
		}
		client, timeout, ok := h.cascadeProbeClientAndTimeout(n, 2*h.probeTimeout)
		if !ok || client == nil {
			continue
		}
		wg.Add(1)
		go func(node NodeConfig, cli *http.Client, to time.Duration) {
			defer wg.Done()
			nctx, ncancel := context.WithTimeout(probeCtx, to)
			defer ncancel()
			code, _, body, err := h.doNodeRequest(
				nctx, cli, node, http.MethodPost,
				"/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory",
				"", reqBody, "application/json",
			)
			if err != nil || code != http.StatusOK || len(bytes.TrimSpace(body)) <= 2 {
				return
			}
			var parsed map[string]any
			if json.Unmarshal(body, &parsed) != nil || len(parsed) == 0 {
				return
			}
			select {
			case hitCh <- node.ID:
				cancel()
			default:
			}
		}(n, client, timeout)
	}
	go func() {
		wg.Wait()
		close(hitCh)
	}()

	nid, ok := <-hitCh
	if !ok || nid == "" {
		return "", false
	}
	h.indexCascade(cid, nid)
	slog.Debug("[HubExt] Resolved hidden cascade/subagent node", "cascade", cid, "node", nid)
	return nid, true
}

// probeRemoteNodeOwnsCascade authoritatively checks whether a specific remote node owns cascadeID.
// Returns (owns, reachable). If the node is offline/unreachable or errors on GetAllCascadeTrajectories,
// reachable is false so callers never evict an offline node's persisted route.
func (h *Hub) probeRemoteNodeOwnsCascade(ctx context.Context, node NodeConfig, cascadeID string) (owns bool, reachable bool) {
	cid := strings.TrimSpace(cascadeID)
	if cid == "" || !node.Enabled {
		return false, false
	}
	client, timeout, ok := h.cascadeProbeClientAndTimeout(node, h.probeTimeout)
	if !ok || client == nil {
		return false, false
	}
	listCtx, listCancel := context.WithTimeout(ctx, timeout)
	defer listCancel()
	code, _, body, err := h.doNodeRequest(
		listCtx, client, node, http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories",
		"", []byte("{}"), "application/json",
	)
	if err != nil || code != http.StatusOK {
		return false, false
	}
	var env struct {
		TrajectorySummaries map[string]map[string]any `json:"trajectorySummaries"`
	}
	if json.Unmarshal(body, &env) == nil && env.TrajectorySummaries != nil {
		if _, found := env.TrajectorySummaries[cid]; found {
			return true, true
		}
	}

	// Also check GetCascadeTrajectory for hidden subagents absent from GetAllCascadeTrajectories.
	reqBody, _ := json.Marshal(map[string]any{"cascadeId": cid})
	getCtx, getCancel := context.WithTimeout(ctx, timeout)
	defer getCancel()
	gCode, _, gBody, gErr := h.doNodeRequest(
		getCtx, client, node, http.MethodPost,
		"/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory",
		"", reqBody, "application/json",
	)
	if gErr == nil && gCode == http.StatusOK && len(bytes.TrimSpace(gBody)) > 2 {
		var parsed map[string]any
		if json.Unmarshal(gBody, &parsed) == nil && parsed["trajectory"] != nil {
			return true, true
		}
	}
	return false, true
}

// authorizeEventCascadeClaim verifies whether claimingNode may claim/index cascadeID from an
// internal node event without hijacking another node's active or offline persisted cascade route.
func (h *Hub) authorizeEventCascadeClaim(ctx context.Context, local http.Handler, cascadeID string, claimingNode NodeConfig) bool {
	cid := strings.TrimSpace(cascadeID)
	if cid == "" {
		return true
	}
	prevOwner, exists := h.lookupCascadeNode(cid)
	if exists && strings.EqualFold(prevOwner, claimingNode.ID) {
		return true
	}
	if exists {
		// Conflict: cascadeID is currently mapped to a different node.
		if prevOwner == LocalNodeID {
			if !h.opts.Headless {
				if local == nil || h.probeLocalCascade(ctx, local, cid) {
					return false
				}
			}
			claimOwns, _ := h.probeRemoteNodeOwnsCascade(ctx, claimingNode, cid)
			if !claimOwns {
				return false
			}
			h.indexCascade(cid, claimingNode.ID)
			return true
		}
		if prevNode, stillExists := h.store.GetNode(prevOwner); stillExists && prevNode.Enabled {
			prevOwns, prevReachable := h.probeRemoteNodeOwnsCascade(ctx, prevNode, cid)
			if !prevReachable || prevOwns {
				return false
			}
			claimOwns, _ := h.probeRemoteNodeOwnsCascade(ctx, claimingNode, cid)
			if !claimOwns {
				return false
			}
			h.indexCascade(cid, claimingNode.ID)
			return true
		}
	}

	// Unindexed (or previous owner was removed/disabled): verify neither local nor any other enabled peer owns cid.
	if !h.opts.Headless && local != nil && h.probeLocalCascade(ctx, local, cid) {
		h.indexCascade(cid, LocalNodeID)
		return false
	}
	otherNodes := h.store.ListNodes()
	var peers []NodeConfig
	for _, n := range otherNodes {
		if n.Enabled && !strings.EqualFold(n.ID, claimingNode.ID) {
			peers = append(peers, n)
		}
	}
	// Check offline snapshots first so an offline peer's known cascade cannot be claimed on cold cache.
	if h.ext != nil {
		for _, peer := range peers {
			if _, snap, ok := h.ext.offlineTrajectories(peer.ID); ok {
				if _, exists := snap[cid]; exists {
					h.indexCascade(cid, peer.ID)
					return false
				}
			}
		}
	}
	var anyPeerUnreachable atomic.Bool
	if len(peers) > 0 {
		probeCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		hitCh := make(chan string, 1)
		var wg sync.WaitGroup
		for _, peer := range peers {
			wg.Add(1)
			go func(p NodeConfig) {
				defer wg.Done()
				owns, reachable := h.probeRemoteNodeOwnsCascade(probeCtx, p, cid)
				if owns {
					select {
					case hitCh <- p.ID:
						cancel()
					default:
					}
					return
				}
				if !reachable {
					anyPeerUnreachable.Store(true)
				}
			}(peer)
		}
		go func() {
			wg.Wait()
			close(hitCh)
		}()
		if otherID, found := <-hitCh; found && otherID != "" {
			h.indexCascade(cid, otherID)
			return false
		}
	}
	// Only record permanent route ownership if every enabled peer was reachable and confirmed absence.
	// When any peer was unreachable ("temporarily unknown"), leave cascadeIndex unpinned so future
	// requests probe live instead of permanently routing to a potentially conflicting node.
	if !anyPeerUnreachable.Load() {
		h.indexCascadeIfUnownedOrSame(cid, claimingNode.ID)
	}
	return true
}

// canIndexCascadeFromSweep prevents a listing sweep from clobbering an existing cascade owner
// when that owner also reported the cascade or is an enabled node that was offline during the sweep.
func (h *Hub) canIndexCascadeFromSweep(cid, candidateNodeID string, reportedBy map[string]bool, okNodes map[string]bool) bool {
	prevOwner, exists := h.lookupCascadeNode(cid)
	if !exists || strings.EqualFold(prevOwner, candidateNodeID) {
		return true
	}
	if reportedBy[prevOwner] {
		return false
	}
	if prevOwner == LocalNodeID {
		return h.opts.Headless || okNodes[LocalNodeID]
	}
	if prevNode, stillExists := h.store.GetNode(prevOwner); stillExists && prevNode.Enabled {
		// Only allow reassignment if prevOwner responded cleanly during this sweep without cid.
		return okNodes[prevOwner]
	}
	return true
}

// =========================================================================
// Pluggable Layer-2 Route Dispatcher
// =========================================================================

func (h *Hub) handleExtensionRoute(w http.ResponseWriter, r *http.Request, local http.Handler) bool {
	path := r.URL.Path
	switch {
	case path == "/gateway/terminals" && r.Method == http.MethodGet:
		h.handleAggregatedTerminals(w, r, local)
		return true
	case path == "/gateway/terminal/create" || path == "/gateway/terminal/input" || path == "/gateway/terminal/close" || path == "/gateway/terminal/stream":
		h.handleTerminalRoute(w, r, local)
		return true
	case path == "/gateway/automations" && r.Method == http.MethodGet:
		h.handleAggregatedAutomations(w, r, local)
		return true
	case strings.HasPrefix(path, "/gateway/automations/"):
		h.handleAutomationActionRoute(w, r, local)
		return true
	case strings.HasPrefix(path, "/gateway/sidecar-ui/"):
		h.handleSidecarUIRoute(w, r, local)
		return true
	case path == "/gateway/projects/create" && r.Method == http.MethodPost:
		h.handleProjectCreateRoute(w, r, local)
		return true
	case path == "/gateway/projects/clone" || path == "/gateway/projects/clone/status" || path == "/gateway/projects/clone/cancel":
		h.handleProjectCloneRoute(w, r, local)
		return true
	case path == "/gateway/fs/dirs" || path == "/gateway/fs/mkdir":
		h.handleFSRoute(w, r, local)
		return true
	case path == "/gateway/subagent/stop" && r.Method == http.MethodPost:
		h.handleSubagentStopRoute(w, r, local)
		return true
	case path == "/gateway/workflow-templates" || path == "/gateway/launchpad-shortcuts" || path == "/gateway/model-preferences":
		h.handleConfigSyncExtensionRoute(w, r, local)
		return true
	case path == "/gateway/diagnostics/logs":
		h.handleDiagnosticLogsRoute(w, r, local)
		return true
	case path == "/gateway/artifacts/snapshots":
		h.handleArtifactSnapshotsRoute(w, r, local)
		return true
	case path == "/gateway/desktop/update" || path == "/gateway/desktop/changelog" || path == "/gateway/desktop/update/apply":
		h.handleDesktopUpdateRoute(w, r, local)
		return true
	case path == "/gateway/slash-commands":
		h.handleSlashCommandsRoute(w, r, local)
		return true
	}
	return false
}

// ---------- Terminals ----------

func (h *Hub) handleAggregatedTerminals(w http.ResponseWriter, r *http.Request, local http.Handler) {
	multiNode := h.isMultiNode()
	remoteNodes := h.filteredRemoteNodes()
	includeLocal := h.includeLocalInAggregation()

	type termResult struct {
		nodeID   string
		nodeName string
		raw      []byte
	}
	var results []termResult
	var mu sync.Mutex
	var wg sync.WaitGroup

	if includeLocal {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			local.ServeHTTP(rec, cloneLocalRequest(r, nil))
			if rec.Code == http.StatusOK {
				mu.Lock()
				results = append(results, termResult{nodeID: LocalNodeID, nodeName: h.localNodeDisplayName(), raw: rec.Body.Bytes()})
				mu.Unlock()
			}
		}()
	}

	for _, n := range remoteNodes {
		wg.Add(1)
		go func(node NodeConfig) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), h.listTimeout)
			defer cancel()
			code, _, body, err := h.doNodeRequest(ctx, h.listClient, node, http.MethodGet, "/gateway/terminals", "", nil, "")
			if err == nil && code == http.StatusOK {
				mu.Lock()
				results = append(results, termResult{nodeID: node.ID, nodeName: node.Name, raw: body})
				mu.Unlock()
			}
		}(n)
	}
	wg.Wait()

	merged := make([]map[string]any, 0, 16)
	for _, res := range results {
		var list []map[string]any
		var env struct {
			Terminals []map[string]any `json:"terminals"`
		}
		if json.Unmarshal(res.raw, &env) == nil && env.Terminals != nil {
			list = env.Terminals
		} else if json.Unmarshal(res.raw, &list) != nil {
			continue
		}
		for _, item := range list {
			if item == nil {
				continue
			}
			tid := firstNonEmpty(stringField(item, "id"), stringField(item, "terminalId"))
			if tid != "" {
				h.ext.indexTerminal(tid, res.nodeID)
			}
			if multiNode {
				prefix := "[" + res.nodeName + "] "
				for _, field := range []string{"name", "title"} {
					if v := stringField(item, field); v != "" && !strings.HasPrefix(v, prefix) {
						item[field] = prefix + v
					}
				}
				item["nodeId"] = res.nodeID
				item["nodeName"] = res.nodeName
			}
			merged = append(merged, item)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"terminals": merged})
}

func (h *Hub) handleTerminalRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	isStream := r.URL.Path == "/gateway/terminal/stream"
	isCreate := r.URL.Path == "/gateway/terminal/create"
	isWrite := !isStream

	targetNodeID := firstNonEmpty(r.URL.Query().Get("node"), r.URL.Query().Get(nodeURIQueryParam))
	explicitTarget := targetNodeID != ""
	overrideQuery := stripNodeQueryParams(r)
	termID := strings.TrimSpace(r.URL.Query().Get("terminalId"))

	var bodyBytes []byte
	var rawMap map[string]any
	modified := false
	var candidatePaths []string

	if !isWebSocketUpgrade(r) && r.Body != nil && r.Method == http.MethodPost {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, 256*1024))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		r.ContentLength = int64(len(bodyBytes))
		if len(bodyBytes) > 0 && json.Unmarshal(bodyBytes, &rawMap) == nil && rawMap != nil {
			if nid := stringField(rawMap, "nodeId"); nid != "" {
				if targetNodeID == "" {
					targetNodeID = nid
					explicitTarget = true
				}
				delete(rawMap, "nodeId")
				modified = true
			}
			if termID == "" {
				termID = firstNonEmpty(stringField(rawMap, "terminalId"), stringField(rawMap, "id"))
			}
			for _, pf := range []string{"cwd", "workspacePath", "workspaceUri"} {
				if rawVal := stringField(rawMap, pf); rawVal != "" {
					if nid, clean, ok := h.decodeNodePathForRequest(rawVal, targetNodeID != ""); ok {
						if targetNodeID == "" {
							targetNodeID = nid
							explicitTarget = true
						}
						rawMap[pf] = clean
						modified = true
						rawVal = clean
					} else if clean, nid, ok := StripNodeHintFromURI(rawVal); ok {
						if targetNodeID == "" {
							targetNodeID = nid
							explicitTarget = true
						}
						rawMap[pf] = clean
						modified = true
						rawVal = clean
					}
					candidatePaths = append(candidatePaths, rawVal)
				}
			}
		}
	}

	if targetNodeID == "" && termID != "" {
		if nid, ok := h.ext.lookupTerminal(termID); ok {
			targetNodeID = nid
		}
	}
	if targetNodeID == "" && rawMap != nil {
		if cid := extractCascadeIDFromMap(rawMap); cid != "" {
			if nid, ok := h.lookupCascadeNode(cid); ok {
				targetNodeID = nid
			}
		}
		if targetNodeID == "" {
			for _, p := range candidatePaths {
				if nid, ok := h.lookupUniqueWorkspaceNode(p); ok {
					targetNodeID = nid
					break
				}
			}
		}
	}

	if modified && rawMap != nil {
		if patched, err := json.Marshal(rawMap); err == nil {
			bodyBytes = patched
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			r.ContentLength = int64(len(bodyBytes))
		}
	}

	remoteNode, useRemote, status, err := h.resolveNodeSelection(targetNodeID, explicitTarget, isWrite, candidatePaths...)
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}

	if !useRemote {
		if isCreate {
			rec := httptest.NewRecorder()
			local.ServeHTTP(rec, cloneLocalRequest(r, bodyBytes))
			if rec.Code >= 200 && rec.Code < 300 {
				var resp map[string]any
				if json.Unmarshal(rec.Body.Bytes(), &resp) == nil {
					if createdID := firstNonEmpty(stringField(resp, "id"), stringField(resp, "terminalId")); createdID != "" {
						h.ext.indexTerminal(createdID, LocalNodeID)
					}
				}
			}
			copyResponseHeaders(w.Header(), rec.Header(), true)
			w.Header().Set("Content-Length", strconv.Itoa(rec.Body.Len()))
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		local.ServeHTTP(w, r)
		return
	}

	if isWebSocketUpgrade(r) {
		h.bridgeWSToNode(w, r, remoteNode, "")
		return
	}

	var inspect func(statusCode int, respBody []byte)
	if isCreate {
		inspect = func(statusCode int, respBody []byte) {
			if statusCode >= 200 && statusCode < 300 {
				var resp map[string]any
				if json.Unmarshal(respBody, &resp) == nil {
					if createdID := firstNonEmpty(stringField(resp, "id"), stringField(resp, "terminalId")); createdID != "" {
						h.ext.indexTerminal(createdID, remoteNode.ID)
					}
				}
			}
		}
	}
	h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, bodyBytes, inspect)
}

// ---------- Automations ----------

func (h *Hub) handleAggregatedAutomations(w http.ResponseWriter, r *http.Request, local http.Handler) {
	multiNode := h.isMultiNode()
	remoteNodes := h.filteredRemoteNodes()
	includeLocal := h.includeLocalInAggregation()

	type autoResult struct {
		nodeID   string
		nodeName string
		raw      []byte
	}
	var results []autoResult
	var mu sync.Mutex
	var wg sync.WaitGroup

	if includeLocal {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			local.ServeHTTP(rec, cloneLocalRequest(r, nil))
			if rec.Code == http.StatusOK {
				mu.Lock()
				results = append(results, autoResult{nodeID: LocalNodeID, nodeName: h.localNodeDisplayName(), raw: rec.Body.Bytes()})
				mu.Unlock()
			}
		}()
	}

	for _, n := range remoteNodes {
		wg.Add(1)
		go func(node NodeConfig) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), h.listTimeout)
			defer cancel()
			code, _, body, err := h.doNodeRequest(ctx, h.listClient, node, http.MethodGet, "/gateway/automations", "", nil, "")
			if err == nil && code == http.StatusOK {
				mu.Lock()
				results = append(results, autoResult{nodeID: node.ID, nodeName: node.Name, raw: body})
				mu.Unlock()
			}
		}(n)
	}
	wg.Wait()

	mergedAutos := make([]map[string]any, 0, 16)
	mergedEvents := make([]map[string]any, 0, 32)
	for _, res := range results {
		var payload struct {
			Automations []map[string]any `json:"automations"`
			Events      []map[string]any `json:"events"`
		}
		if json.Unmarshal(res.raw, &payload) != nil {
			continue
		}
		prefix := "[" + res.nodeName + "] "
		for _, item := range payload.Automations {
			if item == nil {
				continue
			}
			sid := firstNonEmpty(stringField(item, "sidecarId"), stringField(item, "id"))
			if sid != "" {
				h.ext.indexAutomation(sid, res.nodeID)
				h.ext.indexSidecar(sid, res.nodeID)
			}
			if multiNode {
				if name := stringField(item, "name"); name != "" && !strings.HasPrefix(name, prefix) {
					item["name"] = prefix + name
				}
				if title := stringField(item, "title"); title != "" && !strings.HasPrefix(title, prefix) {
					item["title"] = prefix + title
				}
				item["nodeId"] = res.nodeID
				item["nodeName"] = res.nodeName
			}
			mergedAutos = append(mergedAutos, item)
		}
		for _, ev := range payload.Events {
			if ev == nil {
				continue
			}
			if sid := stringField(ev, "sidecarId"); sid != "" {
				h.ext.indexAutomation(sid, res.nodeID)
				h.ext.indexSidecar(sid, res.nodeID)
			}
			if multiNode {
				if sname := stringField(ev, "sidecarName"); sname != "" && !strings.HasPrefix(sname, prefix) {
					ev["sidecarName"] = prefix + sname
				}
				ev["nodeId"] = res.nodeID
			}
			mergedEvents = append(mergedEvents, ev)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"automations": mergedAutos,
		"events":      mergedEvents,
	})
}

func (h *Hub) handleAutomationActionRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	isWrite := r.URL.Path != "/gateway/automations/logs"
	targetNodeID := firstNonEmpty(r.URL.Query().Get("node"), r.URL.Query().Get(nodeURIQueryParam))
	explicitTarget := targetNodeID != ""
	overrideQuery := stripNodeQueryParams(r)
	sidecarID := firstNonEmpty(strings.TrimSpace(r.URL.Query().Get("sidecarId")), strings.TrimSpace(r.URL.Query().Get("id")))

	var bodyBytes []byte
	var rawMap map[string]any
	modified := false
	if r.Body != nil && r.Method == http.MethodPost {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, 512*1024))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		r.ContentLength = int64(len(bodyBytes))
		if len(bodyBytes) > 0 && json.Unmarshal(bodyBytes, &rawMap) == nil && rawMap != nil {
			if nid := stringField(rawMap, "nodeId"); nid != "" {
				if targetNodeID == "" {
					targetNodeID = nid
					explicitTarget = true
				}
				delete(rawMap, "nodeId")
				modified = true
			}
			if sidecarID == "" {
				sidecarID = firstNonEmpty(stringField(rawMap, "sidecarId"), stringField(rawMap, "id"))
			}
		}
	}
	if targetNodeID == "" && sidecarID != "" {
		if nid, ok := h.ext.lookupAutomation(sidecarID); ok {
			targetNodeID = nid
		} else if nid, ok := h.ext.lookupSidecar(sidecarID); ok {
			targetNodeID = nid
		}
	}
	if modified && rawMap != nil {
		if patched, err := json.Marshal(rawMap); err == nil {
			bodyBytes = patched
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			r.ContentLength = int64(len(bodyBytes))
		}
	}

	remoteNode, useRemote, status, err := h.resolveNodeSelection(targetNodeID, explicitTarget, isWrite)
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	if !useRemote {
		local.ServeHTTP(w, r)
		return
	}
	var inspect func(statusCode int, respBody []byte)
	if r.URL.Path == "/gateway/automations/create" {
		inspect = func(statusCode int, respBody []byte) {
			if statusCode >= 200 && statusCode < 300 {
				var resp map[string]any
				if json.Unmarshal(respBody, &resp) == nil {
					if sid := firstNonEmpty(stringField(resp, "sidecarId"), stringField(resp, "id")); sid != "" {
						h.ext.indexAutomation(sid, remoteNode.ID)
						h.ext.indexSidecar(sid, remoteNode.ID)
					}
				}
			}
		}
	}
	h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, bodyBytes, inspect)
}

// ---------- Sidecar Web UI & WS ----------

func (h *Hub) handleSidecarUIRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	explicit := firstNonEmpty(r.URL.Query().Get("node"), r.URL.Query().Get(nodeURIQueryParam))
	overrideQuery := stripNodeQueryParams(r)
	targetNodeID := explicit
	explicitTarget := explicit != ""
	if targetNodeID == "" {
		trimmed := strings.TrimPrefix(r.URL.Path, "/gateway/sidecar-ui/")
		segs := strings.Split(strings.Trim(trimmed, "/"), "/")
		if len(segs) >= 2 && segs[0] != "" && segs[1] != "" {
			if nid, ok := h.ext.lookupSidecar(segs[0] + "/" + segs[1]); ok {
				targetNodeID = nid
			}
		}
		if targetNodeID == "" && len(segs) >= 1 && segs[0] != "" {
			if nid, ok := h.ext.lookupSidecar(segs[0]); ok {
				targetNodeID = nid
			}
		}
	}
	if targetNodeID == "" {
		if ck, err := r.Cookie("mgy_sidecar_node"); err == nil && strings.TrimSpace(ck.Value) != "" {
			targetNodeID = strings.TrimSpace(ck.Value)
		}
	}

	isWrite := r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
	remoteNode, useRemote, status, err := h.resolveNodeSelection(targetNodeID, explicitTarget, isWrite)
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	if explicit != "" {
		http.SetCookie(w, &http.Cookie{
			Name:     "mgy_sidecar_node",
			Value:    explicit,
			Path:     "/gateway/sidecar-ui/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		})
	}
	if !useRemote {
		local.ServeHTTP(w, r)
		return
	}
	if isWebSocketUpgrade(r) {
		h.bridgeWSToNode(w, r, remoteNode, "")
		return
	}
	h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, nil, nil)
}

// ---------- Projects Create & Clone ----------

func (h *Hub) handleProjectCreateRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 512*1024))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	var rawMap map[string]any
	_ = json.Unmarshal(bodyBytes, &rawMap)

	targetNodeID := firstNonEmpty(r.URL.Query().Get("node"), r.URL.Query().Get(nodeURIQueryParam))
	explicitTarget := targetNodeID != ""
	overrideQuery := stripNodeQueryParams(r)
	modified := false
	var candidatePaths []string
	if rawMap != nil {
		if nid := stringField(rawMap, "nodeId"); nid != "" {
			if targetNodeID == "" {
				targetNodeID = nid
				explicitTarget = true
			}
			delete(rawMap, "nodeId")
			modified = true
		}
		if rawPath := stringField(rawMap, "path"); rawPath != "" {
			if nid, clean, ok := h.decodeNodePathForRequest(rawPath, targetNodeID != ""); ok {
				if targetNodeID == "" {
					targetNodeID = nid
					explicitTarget = true
				}
				rawMap["path"] = clean
				modified = true
				rawPath = clean
			}
			if clean, nid, ok := StripNodeHintFromURI(rawPath); ok {
				if targetNodeID == "" {
					targetNodeID = nid
					explicitTarget = true
				}
				rawMap["path"] = clean
				modified = true
				rawPath = clean
			}
			candidatePaths = append(candidatePaths, rawPath)
		}
		if modified {
			if patched, err := json.Marshal(rawMap); err == nil {
				bodyBytes = patched
			}
		}
	}

	remoteNode, useRemote, status, pErr := h.resolveNodeSelection(targetNodeID, explicitTarget, true, candidatePaths...)
	if pErr != nil {
		writeJSONError(w, status, pErr.Error())
		return
	}
	if !useRemote {
		local.ServeHTTP(w, cloneLocalRequest(r, bodyBytes))
		return
	}
	h.forwardHTTPToNodeStatusHook(w, r, remoteNode, "", overrideQuery, bodyBytes, func(statusCode int) {
		if statusCode >= 200 && statusCode < 300 {
			h.BumpEvents()
		}
	})
}

func (h *Hub) handleProjectCloneRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	reqPath := r.URL.Path
	if reqPath == "/gateway/projects/clone/status" {
		targetNodeID := firstNonEmpty(r.URL.Query().Get("node"), r.URL.Query().Get(nodeURIQueryParam))
		explicitTarget := targetNodeID != ""
		overrideQuery := stripNodeQueryParams(r)
		jobID := strings.TrimSpace(r.URL.Query().Get("jobId"))
		if targetNodeID == "" && jobID != "" {
			if nid, ok := h.ext.lookupCloneJob(jobID); ok {
				targetNodeID = nid
			}
		}
		remoteNode, useRemote, status, err := h.resolveNodeSelection(targetNodeID, explicitTarget, false)
		if err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
		if !useRemote {
			local.ServeHTTP(w, r)
			return
		}
		h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, nil, nil)
		return
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 512*1024))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	var rawMap map[string]any
	_ = json.Unmarshal(bodyBytes, &rawMap)

	targetNodeID := firstNonEmpty(r.URL.Query().Get("node"), r.URL.Query().Get(nodeURIQueryParam))
	explicitTarget := targetNodeID != ""
	overrideQuery := stripNodeQueryParams(r)
	modified := false
	var candidatePaths []string
	if rawMap != nil {
		if nid := stringField(rawMap, "nodeId"); nid != "" {
			if targetNodeID == "" {
				targetNodeID = nid
				explicitTarget = true
			}
			delete(rawMap, "nodeId")
			modified = true
		}
		if reqPath == "/gateway/projects/clone/cancel" {
			if jobID := stringField(rawMap, "jobId"); jobID != "" && targetNodeID == "" {
				if nid, ok := h.ext.lookupCloneJob(jobID); ok {
					targetNodeID = nid
				}
			}
		} else {
			cloneDirName := extractCloneFolderName(rawMap)
			for _, pf := range []string{"targetDir", "parentDir", "parentDirUri", "destDir", "path"} {
				if rawVal := stringField(rawMap, pf); rawVal != "" {
					if nid, clean, ok := h.decodeNodePathForRequest(rawVal, targetNodeID != ""); ok {
						if targetNodeID == "" {
							targetNodeID = nid
							explicitTarget = true
						}
						rawMap[pf] = clean
						modified = true
						rawVal = clean
					}
					if clean, nid, ok := StripNodeHintFromURI(rawVal); ok {
						if targetNodeID == "" {
							targetNodeID = nid
							explicitTarget = true
						}
						rawMap[pf] = clean
						modified = true
						rawVal = clean
					}
					candidatePaths = append(candidatePaths, rawVal)
					if (pf == "parentDir" || pf == "parentDirUri") && cloneDirName != "" {
						if normParent := normalizePolicyPath(rawVal); normParent != "" {
							candidatePaths = append(candidatePaths, path.Join(normParent, cloneDirName))
						}
					}
				}
			}
		}
		if modified {
			if patched, err := json.Marshal(rawMap); err == nil {
				bodyBytes = patched
			}
		}
	}

	remoteNode, useRemote, status, pErr := h.resolveNodeSelection(targetNodeID, explicitTarget, true, candidatePaths...)
	if pErr != nil {
		writeJSONError(w, status, pErr.Error())
		return
	}
	if !useRemote {
		rec := httptest.NewRecorder()
		local.ServeHTTP(rec, cloneLocalRequest(r, bodyBytes))
		if reqPath == "/gateway/projects/clone" && rec.Code >= 200 && rec.Code < 300 {
			var resp map[string]any
			if json.Unmarshal(rec.Body.Bytes(), &resp) == nil {
				if jid := stringField(resp, "jobId"); jid != "" {
					h.ext.recordCloneJob(jid, LocalNodeID)
				}
			}
		}
		copyResponseHeaders(w.Header(), rec.Header(), true)
		w.Header().Set("Content-Length", strconv.Itoa(rec.Body.Len()))
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}

	var inspect func(statusCode int, respBody []byte)
	if reqPath == "/gateway/projects/clone" {
		inspect = func(statusCode int, respBody []byte) {
			if statusCode >= 200 && statusCode < 300 {
				var resp map[string]any
				if json.Unmarshal(respBody, &resp) == nil {
					if jid := stringField(resp, "jobId"); jid != "" {
						h.ext.recordCloneJob(jid, remoteNode.ID)
					}
				}
			}
		}
	}
	h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, bodyBytes, inspect)
}

// ---------- Filesystem Directory Listing & Mkdir ----------

func (h *Hub) handleFSRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	isMkdir := r.URL.Path == "/gateway/fs/mkdir"
	targetNodeID := firstNonEmpty(r.URL.Query().Get("node"), r.URL.Query().Get(nodeURIQueryParam))
	explicitTarget := targetNodeID != ""

	q := r.URL.Query()
	queryModified := false
	var candidatePaths []string
	if rawP := strings.TrimSpace(q.Get("path")); rawP != "" {
		if nid, clean, ok := h.decodeNodePathForRequest(rawP, targetNodeID != ""); ok {
			if targetNodeID == "" {
				targetNodeID = nid
				explicitTarget = true
			}
			q.Set("path", clean)
			queryModified = true
			rawP = clean
		}
		candidatePaths = append(candidatePaths, rawP)
	}

	var bodyBytes []byte
	if isMkdir && r.Body != nil {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, 128*1024))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		var rawMap map[string]any
		if json.Unmarshal(bodyBytes, &rawMap) == nil && rawMap != nil {
			modified := false
			if nid := stringField(rawMap, "nodeId"); nid != "" {
				if targetNodeID == "" {
					targetNodeID = nid
					explicitTarget = true
				}
				delete(rawMap, "nodeId")
				modified = true
			}
			for _, pf := range []string{"parentPath", "path"} {
				if rawVal := stringField(rawMap, pf); rawVal != "" {
					if nid, clean, ok := h.decodeNodePathForRequest(rawVal, targetNodeID != ""); ok {
						if targetNodeID == "" {
							targetNodeID = nid
							explicitTarget = true
						}
						rawMap[pf] = clean
						modified = true
						rawVal = clean
					}
					candidatePaths = append(candidatePaths, rawVal)
					if dirName := stringField(rawMap, "name"); dirName != "" {
						normParent := normalizePolicyPath(rawVal)
						cleanName := strings.ReplaceAll(strings.TrimSpace(dirName), "\\", "/")
						if normParent != "" && cleanName != "" {
							candidatePaths = append(candidatePaths, path.Join(normParent, cleanName))
						}
					}
				}
			}
			if modified {
				if patched, err := json.Marshal(rawMap); err == nil {
					bodyBytes = patched
				}
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		r.ContentLength = int64(len(bodyBytes))
	}

	var overrideQuery *string
	if queryModified || q.Has("node") || q.Has(nodeURIQueryParam) {
		q.Del("node")
		q.Del(nodeURIQueryParam)
		enc := q.Encode()
		overrideQuery = &enc
		r.URL.RawQuery = enc
	}

	remoteNode, useRemote, status, err := h.resolveNodeSelection(targetNodeID, explicitTarget, isMkdir, candidatePaths...)
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	if !useRemote {
		local.ServeHTTP(w, r)
		return
	}
	h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, bodyBytes, nil)
}

// ---------- Hidden Subagent Stop ----------

func (h *Hub) handleSubagentStopRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	var req struct {
		ConversationID string `json:"conversationId"`
		CascadeID      string `json:"cascadeId"`
		NodeID         string `json:"nodeId"`
	}
	_ = json.Unmarshal(bodyBytes, &req)
	var rawMap map[string]any
	if len(bodyBytes) > 0 {
		_ = json.Unmarshal(bodyBytes, &rawMap)
	}
	targetNodeID, bodyModified, overrideQuery := extractNodeHintFromQueryOrMap(r, rawMap)
	if targetNodeID == "" {
		targetNodeID = strings.TrimSpace(req.NodeID)
	}
	if bodyModified && rawMap != nil {
		if patched, err := json.Marshal(rawMap); err == nil {
			bodyBytes = patched
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	r.ContentLength = int64(len(bodyBytes))

	cid := firstNonEmpty(
		strings.TrimSpace(req.ConversationID),
		strings.TrimSpace(req.CascadeID),
		extractCascadeIDFromQuery(r.URL.Query()),
		extractCascadeIDFromMap(rawMap),
	)
	explicitTarget := targetNodeID != ""

	if targetNodeID == "" && cid != "" {
		var ok bool
		targetNodeID, ok = h.lookupCascadeNode(cid)
		if !ok && len(h.filteredRemoteNodes()) > 0 {
			h.refreshCascadeIndexQuick(r.Context())
			targetNodeID, ok = h.lookupCascadeNode(cid)
		}
		if !ok {
			targetNodeID, ok = h.probeHiddenCascadeNode(r.Context(), cid)
		}
		if !ok && !h.opts.Headless && local != nil {
			if h.probeLocalCascade(r.Context(), local, cid) {
				targetNodeID = LocalNodeID
				ok = true
				h.indexCascade(cid, LocalNodeID)
			}
		}
		if !ok || targetNodeID == "" {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("cascade not found: %s", cid))
			return
		}
	}

	candidatePaths := extractCascadeCandidatePaths(r.URL.Query(), rawMap)
	if h.ext != nil && cid != "" {
		if cached := h.ext.lookupCascadeWorkspaces(cid); len(cached) > 0 {
			candidatePaths = append(candidatePaths, cached...)
		}
	}

	remoteNode, useRemote, status, pErr := h.resolveNodeSelection(targetNodeID, explicitTarget, true, candidatePaths...)
	if pErr != nil {
		writeJSONError(w, status, pErr.Error())
		return
	}
	if !useRemote {
		local.ServeHTTP(w, r)
		return
	}
	if h.ext != nil {
		if err := h.ext.checkWorktreePRRemotePolicy(r.Context(), remoteNode, true, r.URL.Query(), rawMap, candidatePaths); err != nil {
			writeJSONError(w, http.StatusForbidden, err.Error())
			return
		}
	}
	h.forwardHTTPToNodeStatusHook(w, r, remoteNode, "", overrideQuery, bodyBytes, func(statusCode int) {
		if statusCode >= 200 && statusCode < 300 {
			h.BumpEvents()
		}
	})
}

func (h *Hub) resolveNodeSelection(targetNodeID string, explicit bool, write bool, candidatePaths ...string) (NodeConfig, bool, int, error) {
	if explicit || strings.TrimSpace(targetNodeID) != "" {
		return h.resolveExplicitTargetNode(targetNodeID, write, false, candidatePaths...)
	}
	remoteNode, useRemote, err := h.resolveTargetNode(targetNodeID, write, candidatePaths...)
	if err != nil {
		return NodeConfig{}, false, http.StatusForbidden, err
	}
	return remoteNode, useRemote, 0, nil
}

func (h *Hub) resolveTargetNode(targetNodeID string, write bool, candidatePaths ...string) (NodeConfig, bool, error) {
	if strings.TrimSpace(targetNodeID) != "" {
		n, useRemote, _, err := h.resolveExplicitTargetNode(targetNodeID, write, false, candidatePaths...)
		return n, useRemote, err
	}
	remoteNode, useRemote := h.pickTargetForAction(write)
	if useRemote {
		if err := h.checkNodePolicy(remoteNode, write, candidatePaths...); err != nil {
			return NodeConfig{}, false, err
		}
	}
	return remoteNode, useRemote, nil
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func extractCloneFolderName(rawMap map[string]any) string {
	if rawMap == nil {
		return ""
	}
	if fn := stringField(rawMap, "folderName"); fn != "" {
		return strings.ReplaceAll(fn, "\\", "/")
	}
	rawRepo := firstNonEmpty(stringField(rawMap, "repoSlug"), stringField(rawMap, "repoUrl"))
	if rawRepo == "" {
		return ""
	}
	if idx := strings.IndexAny(rawRepo, "?#"); idx >= 0 {
		rawRepo = rawRepo[:idx]
	}
	rawRepo = strings.TrimSpace(rawRepo)
	rawRepo = strings.TrimRight(rawRepo, "/")
	if rawRepo == "" {
		return ""
	}
	for _, prefix := range []string{"git@github.com:", "https://github.com/", "http://github.com/"} {
		if strings.HasPrefix(rawRepo, prefix) {
			rest := strings.TrimPrefix(rawRepo, prefix)
			parts := strings.Split(strings.Trim(rest, "/"), "/")
			if len(parts) >= 2 {
				return strings.TrimSuffix(parts[1], ".git")
			}
		}
	}
	if strings.HasPrefix(rawRepo, "git@") {
		if colon := strings.IndexByte(rawRepo, ':'); colon >= 0 {
			rawRepo = rawRepo[colon+1:]
		}
	}
	parts := strings.Split(rawRepo, "/")
	last := strings.TrimSpace(parts[len(parts)-1])
	return strings.TrimSuffix(last, ".git")
}

func sortProjectsSlice(items []proxy.ProjectItem) {
	sort.SliceStable(items, func(i, j int) bool {
		ti, tj := items[i].LastActive, items[j].LastActive
		if ti != nil && tj != nil && !ti.Equal(*tj) {
			return ti.After(*tj)
		}
		if ti != nil && tj == nil {
			return true
		}
		if ti == nil && tj != nil {
			return false
		}
		if items[i].SessionCount != items[j].SessionCount {
			return items[i].SessionCount > items[j].SessionCount
		}
		return items[i].Name < items[j].Name
	})
}

// =========================================================================
// Multi-Node Security Hardening & v1.3.0+ Policy Adapters
// =========================================================================

func (e *hubExtensions) isRegAuthThrottled(rateKey string) bool {
	if e == nil || e.regFails == nil {
		return false
	}
	return e.regFails.isThrottled(rateKey)
}

func (e *hubExtensions) recordRegAuthFailure(rateKey string) bool {
	if e == nil || e.regFails == nil {
		return false
	}
	return e.regFails.recordFailure(rateKey)
}

func (e *hubExtensions) clearRegAuthFailure(rateKey string) {
	if e == nil || e.regFails == nil {
		return
	}
	e.regFails.clear(rateKey)
}

// findNodeByID performs a case-insensitive lookup strictly by NodeConfig.ID (never by Display Name).
func (h *Hub) findNodeByID(nodeID string) (NodeConfig, bool) {
	id := strings.TrimSpace(nodeID)
	if id == "" || h.store == nil {
		return NodeConfig{}, false
	}
	for _, n := range h.store.ListNodes() {
		if strings.EqualFold(n.ID, id) {
			return n, true
		}
	}
	return NodeConfig{}, false
}

// prepareRegisteredNodeCredentials enforces existing-node takeover protection on /api/v1/hub/register,
// blocks revoked nodes (PendingEnroll) from non-pinned re-registration, allows first-time onboarding of
// pre-seeded policy nodes (Token == "" && !PendingEnroll), rotates legacy derived tokens, and mints
// independent high-entropy random tokens for newly registered nodes.
func (h *Hub) prepareRegisteredNodeCredentials(nodeID, reqToken, transport string) (canonID, token string, status int, err error) {
	reqToken = strings.TrimSpace(reqToken)
	if existing, exists := h.findNodeByID(nodeID); exists {
		if !existing.Enabled {
			return "", "", http.StatusForbidden, fmt.Errorf("node is disabled")
		}
		if existing.PendingEnroll {
			return "", "", http.StatusForbidden, fmt.Errorf("node token revoked; re-enroll with a node-pinned ticket")
		}
		if existing.Token == "" {
			// Pre-seeded policy entry in hub_nodes.json: allow first-time authenticated enrollment.
			return existing.ID, MintRandomNodeToken(), 0, nil
		}
		if !ConstantTimeEquals(reqToken, existing.Token) {
			return "", "", http.StatusConflict, fmt.Errorf("node_id already registered; matching node_token required")
		}
		outTok := existing.Token
		if IsLegacyDerivedNodeToken(outTok, h.store.Secret(), existing.ID) {
			outTok = MintRandomNodeToken()
			slog.Info("[Hub] Rotated legacy derived node token on register", "node_id", existing.ID)
		}
		return existing.ID, outTok, 0, nil
	}
	if transport == TransportTunnel && h.tunnels != nil && h.tunnels.IsConnected(nodeID) {
		return "", "", http.StatusConflict, fmt.Errorf("tunnel already connected for node_id")
	}
	return nodeID, MintRandomNodeToken(), 0, nil
}

type explicitEnrollParams struct {
	EnrollToken   string
	ReqNodeID     string
	ReqName       string
	ReqOS         string
	ReqVersion    string
	ReqToken      string
	Transport     string
	BaseURL       string
	IsTunnelDial  bool
	ClientIP      string
	RecordFailure func() bool
	ClearFailure  func()
}

// authenticateExplicitEnroll handles explicit one-time enrollment tickets uniformly across BOTH
// POST /api/v1/hub/register and GET /api/v1/hub/tunnel:
//   - Checks short-lived idempotent retry receipts so dropped initial responses recover cleanly.
//   - Validates the explicit ticket BEFORE ever trusting an existing NodeToken (never silently drops new policy).
//   - Enforces node-pinned ticket requirement on revoked (PendingEnroll) nodes.
//   - Merges existing + ticket policy atomically, rotates to a fresh random NodeToken, and records a retry receipt.
func (h *Hub) authenticateExplicitEnroll(p explicitEnrollParams) (NodeConfig, int, string, bool) {
	reqNodeID := SanitizeNodeID(p.ReqNodeID)
	reqToken := strings.TrimSpace(p.ReqToken)

	// 1. Idempotent retry recovery (within short TTL before first authenticated request).
	if rec, ok := h.store.LookupEnrollReceipt(p.EnrollToken); ok {
		if node, exists := h.findNodeByID(rec.NodeID); exists &&
			node.Enabled && !node.PendingEnroll &&
			ConstantTimeEquals(node.Token, rec.NodeToken) {
			reqIDMatch := (reqNodeID == "" && rec.ReqNodeID == "") ||
				(reqNodeID != "" && (strings.EqualFold(reqNodeID, node.ID) ||
					(rec.ReqNodeID != "" && strings.EqualFold(reqNodeID, rec.ReqNodeID))))
			if reqIDMatch {
				if p.IsTunnelDial && h.tunnels != nil && h.tunnels.IsConnected(node.ID) {
					return NodeConfig{}, http.StatusConflict, "tunnel already connected for node_id", false
				}
				if p.ClearFailure != nil {
					p.ClearFailure()
				}
				return node, 0, "", false
			}
		}
	}

	// 2. Validate ticket without falling back to an existing NodeToken.
	ticket, ok := h.store.PeekEnrollToken(p.EnrollToken)
	if !ok {
		throttled := p.RecordFailure != nil && p.RecordFailure()
		if throttled {
			return NodeConfig{}, http.StatusTooManyRequests, "too many failed registration attempts", true
		}
		return NodeConfig{}, http.StatusUnauthorized, "unauthorized: invalid or expired enroll token", false
	}

	// 3. Resolve target NodeID and verify eligibility on existing nodes.
	tokNode, tokOK := h.store.ValidateNodeToken(reqToken)
	nodeID := reqNodeID
	if ticket.NodeID != "" {
		nodeID = ticket.NodeID
	} else if tokOK && (reqNodeID == "" || strings.EqualFold(reqNodeID, tokNode.ID)) {
		nodeID = tokNode.ID
	}
	if nodeID == "" || strings.EqualFold(nodeID, LocalNodeID) {
		nodeID = SanitizeNodeID(p.ReqName)
	}
	if nodeID == "" || strings.EqualFold(nodeID, LocalNodeID) {
		if ticket.NodeName != "" {
			nodeID = SanitizeNodeID(ticket.NodeName)
		}
	}
	if nodeID == "" || strings.EqualFold(nodeID, LocalNodeID) {
		nodeID = "node-" + randomHex(4)
	}

	var preExisting *NodeConfig
	reEnrollingAuthenticated := false
	if existing, exists := h.findNodeByID(nodeID); exists {
		if !existing.Enabled {
			return NodeConfig{}, http.StatusForbidden, "node is disabled", false
		}
		ticketPinnedToExisting := ticket.NodeID != "" && strings.EqualFold(ticket.NodeID, existing.ID)
		hasMatchingToken := existing.Token != "" && !existing.PendingEnroll && ConstantTimeEquals(reqToken, existing.Token)
		if existing.PendingEnroll {
			if !ticketPinnedToExisting {
				return NodeConfig{}, http.StatusForbidden, "node token revoked; re-enroll with a node-pinned ticket", false
			}
		} else if existing.Token != "" {
			if !hasMatchingToken && !ticketPinnedToExisting {
				return NodeConfig{}, http.StatusConflict, "node_id already registered; matching node_token or node-pinned enroll ticket required", false
			}
		}
		nodeID = existing.ID
		cp := existing
		preExisting = &cp
		reEnrollingAuthenticated = hasMatchingToken || ticketPinnedToExisting
	}

	if p.IsTunnelDial && !reEnrollingAuthenticated && h.tunnels != nil && h.tunnels.IsConnected(nodeID) {
		return NodeConfig{}, http.StatusConflict, "tunnel already connected for node_id", false
	}

	// 4. Atomically consume the single-use ticket.
	consumedTicket, consumed := h.store.ConsumeEnrollToken(p.EnrollToken, nodeID)
	if !consumed {
		throttled := p.RecordFailure != nil && p.RecordFailure()
		if throttled {
			return NodeConfig{}, http.StatusTooManyRequests, "too many failed registration attempts", true
		}
		return NodeConfig{}, http.StatusUnauthorized, "unauthorized: enroll token already consumed or expired", false
	}
	if p.ClearFailure != nil {
		p.ClearFailure()
	}

	name := strings.TrimSpace(p.ReqName)
	if name == "" && consumedTicket.NodeName != "" {
		name = consumedTicket.NodeName
	}
	if name == "" && preExisting != nil && preExisting.Name != "" {
		name = preExisting.Name
	}
	if name == "" {
		name = nodeID
	}

	finalBaseURL := p.BaseURL
	if p.Transport == TransportTunnel {
		finalBaseURL = TunnelBaseURL(nodeID)
	}
	readOnly, denyPaths := MergeNodePolicy(preExisting, &consumedTicket)
	freshToken := MintRandomNodeToken()

	cfg, err := h.store.UpsertNode(NodeConfig{
		ID:            nodeID,
		Name:          name,
		BaseURL:       finalBaseURL,
		Token:         freshToken,
		OS:            strings.TrimSpace(p.ReqOS),
		Version:       strings.TrimSpace(p.ReqVersion),
		Transport:     p.Transport,
		ReadOnly:      readOnly,
		DenyPaths:     denyPaths,
		Static:        false,
		PendingEnroll: false,
		Enabled:       true,
	})
	if err != nil {
		return NodeConfig{}, http.StatusBadRequest, err.Error(), false
	}

	h.store.RecordEnrollReceipt(p.EnrollToken, reqNodeID, cfg)
	if !p.IsTunnelDial && preExisting != nil && h.tunnels != nil {
		h.tunnels.Disconnect(cfg.ID)
	}
	return cfg, 0, "", false
}

// IssueEnrollToken mints a short-lived single-use node enrollment ticket.
func (h *Hub) IssueEnrollToken(opts EnrollOptions) EnrollTicket {
	return h.store.IssueEnrollToken(opts)
}

// handleHubEnroll handles POST /gateway/hub/enroll (local admin only) to mint a short-lived
// single-use node enrollment token so workstations never need the shared cluster secret.
func (h *Hub) handleHubEnroll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !isLocalAdminCaller(r) {
		writeJSONError(w, http.StatusForbidden, "forbidden: local admin required")
		return
	}
	var req struct {
		NodeID     string   `json:"node_id"`
		NodeName   string   `json:"node_name"`
		Name       string   `json:"name"`
		ReadOnly   bool     `json:"read_only"`
		DenyPaths  []string `json:"deny_paths"`
		TTLSeconds int      `json:"ttl_seconds"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 32*1024)).Decode(&req); err != nil && err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "invalid json")
			return
		}
	}
	name := strings.TrimSpace(req.NodeName)
	if name == "" {
		name = strings.TrimSpace(req.Name)
	}
	ttl := defaultEnrollTokenTTL
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	}
	ticket := h.store.IssueEnrollToken(EnrollOptions{
		NodeID:    req.NodeID,
		NodeName:  name,
		ReadOnly:  req.ReadOnly,
		DenyPaths: req.DenyPaths,
		TTL:       ttl,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"hub_id":     h.hubID,
		"hub_name":   h.hubName,
		"token":      ticket.Token,
		"node_id":    ticket.NodeID,
		"node_name":  ticket.NodeName,
		"read_only":  ticket.ReadOnly,
		"deny_paths": ticket.DenyPaths,
		"expires_at": ticket.ExpiresAt,
	})
}

// handleHubRevokeLegacy handles POST /gateway/hub/revoke-legacy (local admin only) to revoke
// legacy derived node tokens (or all node tokens when {"all": true}) while preserving node policies.
func (h *Hub) handleHubRevokeLegacy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !isLocalAdminCaller(r) {
		writeJSONError(w, http.StatusForbidden, "forbidden: local admin required")
		return
	}
	var req struct {
		All bool `json:"all"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil && err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "invalid json")
			return
		}
	}
	revoked, err := h.store.RevokeLegacyNodeTokens(req.All)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("revoke tokens failed: %v", err))
		return
	}
	ids := make([]string, 0, len(revoked))
	for _, n := range revoked {
		ids = append(ids, n.ID)
		if h.tunnels != nil {
			h.tunnels.Disconnect(n.ID)
		}
		h.stopRemoteEventWatcher(n.ID)
	}
	if len(ids) > 0 {
		h.BumpEvents()
		slog.Info("[Hub] Revoked node tokens", "all", req.All, "count", len(ids), "node_ids", ids)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"revoked_ids": ids,
		"count":       len(ids),
	})
}

func isExtensionReadOnlyRPC(path string) bool {
	switch path {
	case "/gateway/ai-assist/translate",
		"/gateway/diagnostics/logs",
		"/gateway/artifacts/snapshots",
		"/gateway/desktop/update",
		"/gateway/desktop/changelog",
		"/gateway/slash-commands",
		"/gateway/git/status",
		"/gateway/git/branches",
		"/gateway/search/code",
		"/gateway/search/files",
		"/gateway/context/mentions",
		"/gateway/cascade/revert/preview",
		"/gateway/github/pull-requests",
		"/gateway/tasks/background/log",
		"/gateway/cascade/focus",
		"/gateway/cascade/touch",
		"/gateway/cascade/invalidate",
		"/gateway/narration":
		return true
	}
	return false
}

// forwardWorkspaceSearchWithDenyFilter forwards /gateway/search/{code,files} to a remote node
// (propagating X-Mgy-Deny-Paths) and also strips any hits matching node.DenyPaths on the Hub
// side as defense-in-depth for older node binaries.
func (h *Hub) forwardWorkspaceSearchWithDenyFilter(w http.ResponseWriter, r *http.Request, node NodeConfig, overrideQuery *string, bodyBytes []byte) {
	rawQuery := r.URL.RawQuery
	if overrideQuery != nil {
		rawQuery = *overrideQuery
	}
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	code, hdr, respBody, err := h.doNodeRequest(r.Context(), h.rpcClient, node, r.Method, r.URL.Path, rawQuery, bodyBytes, ct)
	if err != nil {
		h.markNodeError(node.ID, err)
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("node %s unreachable: %v", node.Name, err))
		return
	}
	if code == http.StatusOK && len(respBody) > 0 && len(node.DenyPaths) > 0 {
		var envelope map[string]any
		if json.Unmarshal(respBody, &envelope) == nil {
			if rawResults, ok := envelope["results"].([]any); ok {
				filtered := make([]any, 0, len(rawResults))
				for _, item := range rawResults {
					m, ok := item.(map[string]any)
					if !ok {
						filtered = append(filtered, item)
						continue
					}
					hitPath := stringField(m, "path")
					hitURI := stringField(m, "uri")
					if h.checkNodePolicy(node, false, hitPath, hitURI) != nil {
						continue
					}
					filtered = append(filtered, item)
				}
				envelope["results"] = filtered
				if patched, mErr := json.Marshal(envelope); mErr == nil {
					respBody = patched
				}
			}
		}
	}
	copyResponseHeaders(w.Header(), hdr, true)
	w.Header().Set("Content-Length", strconv.Itoa(len(respBody)))
	w.WriteHeader(code)
	_, _ = w.Write(respBody)
}

func stripNodeQueryParams(r *http.Request) *string {
	q := r.URL.Query()
	if !q.Has("node") && !q.Has(nodeURIQueryParam) {
		return nil
	}
	q.Del("node")
	q.Del(nodeURIQueryParam)
	enc := q.Encode()
	r.URL.RawQuery = enc
	return &enc
}

func extractNodeHintFromQueryOrMap(r *http.Request, rawMap map[string]any) (targetNodeID string, bodyModified bool, overrideQuery *string) {
	targetNodeID = firstNonEmpty(r.URL.Query().Get("node"), r.URL.Query().Get(nodeURIQueryParam))
	overrideQuery = stripNodeQueryParams(r)
	if rawMap != nil {
		if nid := stringField(rawMap, "nodeId"); nid != "" {
			if targetNodeID == "" {
				targetNodeID = nid
			}
			delete(rawMap, "nodeId")
			bodyModified = true
		}
	}
	return targetNodeID, bodyModified, overrideQuery
}

// resolveExplicitTargetNode resolves an explicit node selector fail-closed (no silent fallback).
func (h *Hub) resolveExplicitTargetNode(explicit string, write bool, allowLocalWhenHeadless bool, candidatePaths ...string) (NodeConfig, bool, int, error) {
	explicit = strings.TrimSpace(explicit)
	if strings.EqualFold(explicit, LocalNodeID) {
		if !h.opts.Headless || allowLocalWhenHeadless {
			return NodeConfig{}, false, 0, nil
		}
		return NodeConfig{}, false, http.StatusNotFound, fmt.Errorf("local node unavailable in headless hub mode")
	}
	n, ok := h.store.GetNode(explicit)
	if !ok {
		return NodeConfig{}, false, http.StatusNotFound, fmt.Errorf("unknown node: %s", explicit)
	}
	if !n.Enabled {
		return NodeConfig{}, false, http.StatusForbidden, fmt.Errorf("node %s is disabled", n.Name)
	}
	if err := h.checkNodePolicy(n, write, candidatePaths...); err != nil {
		return NodeConfig{}, false, http.StatusForbidden, err
	}
	return n, true, 0, nil
}

// extractCascadeCandidatePaths collects workspace/file/path strings from query and JSON body
// so DenyPaths policy checks apply consistently to cascade-routed requests.
func extractCascadeCandidatePaths(q url.Values, rawMap map[string]any) []string {
	var paths []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		s := strings.TrimSpace(raw)
		if s == "" {
			return
		}
		if _, dup := seen[s]; dup {
			return
		}
		seen[s] = struct{}{}
		paths = append(paths, s)
	}
	for _, key := range []string{"path", "workspace", "workspaceUri", "cwd", "uri", "file", "filePath", "targetPath", "repoPath", "repoRoot", "repoUri", "worktreeDirUri", "targetWorkspaceUri", "workspacePath", "targetDir", "parentDir", "parentDirUri", "destDir"} {
		add(q.Get(key))
	}
	if rawMap != nil {
		for _, key := range []string{"path", "workspace", "workspaceUri", "cwd", "uri", "file", "filePath", "targetPath", "repoPath", "repoRoot", "repoUri", "worktreeDirUri", "targetWorkspaceUri", "workspacePath", "targetDir", "parentDir", "parentDirUri", "destDir"} {
			add(stringField(rawMap, key))
		}
		if uris, ok := rawMap["workspaceUris"].([]any); ok {
			for _, u := range uris {
				if us, ok := u.(string); ok {
					add(us)
				}
			}
		}
	}
	return paths
}

func isTunnelTargetRef(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil {
			_, ok := ParseTunnelHost(u.Host)
			return ok
		}
		return false
	}
	_, ok := ParseTunnelHost(s)
	return ok
}

func (h *Hub) handleHubPairStartRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !isLocalAdminCaller(r) {
		writeJSONError(w, http.StatusForbidden, "forbidden: local admin access required")
		return
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 16*1024))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid json")
		return
	}
	var req struct {
		Target  string `json:"target"`
		BaseURL string `json:"base_url"`
		URL     string `json:"url"`
	}
	if err := json.Unmarshal(bodyBytes, &req); err == nil {
		target := firstNonEmpty(req.Target, req.BaseURL, req.URL)
		if isTunnelTargetRef(target) {
			writeJSONError(w, http.StatusBadRequest, "tunnel nodes cannot be paired via LAN confirmation code")
			return
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	r.ContentLength = int64(len(bodyBytes))
	h.handleHubPairStart(w, r)
}

func (h *Hub) handleHubPairConfirmRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !isLocalAdminCaller(r) {
		writeJSONError(w, http.StatusForbidden, "forbidden: local admin access required")
		return
	}
	var req HubPairConfirmInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if isTunnelTargetRef(firstNonEmpty(req.BaseURL, req.Target)) {
		writeJSONError(w, http.StatusBadRequest, "tunnel nodes cannot be paired via LAN confirmation code")
		return
	}
	cfg, err := h.ConfirmPairWithTarget(r.Context(), req)
	if err != nil {
		if pe, ok := err.(*HubPairError); ok {
			writeJSON(w, pe.StatusCode, map[string]any{
				"error":              pe.Message,
				"attempts_remaining": pe.AttemptsRemaining,
			})
			return
		}
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	// Ensure a node previously registered as TransportTunnel that explicitly re-pairs over LAN
	// does not retain stale TransportTunnel alongside a LAN BaseURL.
	if cfg.Transport == TransportTunnel && !isTunnelTargetRef(cfg.BaseURL) {
		cfg.Transport = TransportLAN
		if updated, uErr := h.store.UpsertNode(cfg); uErr == nil {
			cfg = updated
		}
	}
	safeCfg := cfg
	safeCfg.Token = ""
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"node":   safeCfg,
	})
}

func (h *Hub) handleHubSelfUpdateRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	var bodyBytes []byte
	var rawMap map[string]any
	if r.Body != nil && r.Method == http.MethodPost {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, 32*1024))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		if len(bodyBytes) > 0 {
			_ = json.Unmarshal(bodyBytes, &rawMap)
		}
	}
	targetNodeID, bodyModified, overrideQuery := extractNodeHintFromQueryOrMap(r, rawMap)
	if bodyModified && rawMap != nil {
		if patched, err := json.Marshal(rawMap); err == nil {
			bodyBytes = patched
		}
	}
	if bodyBytes != nil {
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		r.ContentLength = int64(len(bodyBytes))
	}

	// Default /gateway/self/* (unscoped or ?node=local) targets the Hub process itself, even in headless mode.
	if targetNodeID == "" || strings.EqualFold(targetNodeID, LocalNodeID) {
		local.ServeHTTP(w, r)
		return
	}

	isWrite := r.URL.Path == "/gateway/self/update/apply"
	remoteNode, useRemote, status, err := h.resolveExplicitTargetNode(targetNodeID, isWrite, true)
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	if !useRemote {
		local.ServeHTTP(w, r)
		return
	}
	h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, bodyBytes, nil)
}

func (h *Hub) resolveAIAssistTarget(r *http.Request, bodyBytes []byte, write bool) (NodeConfig, bool, []byte, *string, int, error) {
	var rawMap map[string]any
	if len(bodyBytes) > 0 {
		_ = json.Unmarshal(bodyBytes, &rawMap)
	}
	targetNodeID, bodyModified, overrideQuery := extractNodeHintFromQueryOrMap(r, rawMap)
	if bodyModified && rawMap != nil {
		if patched, err := json.Marshal(rawMap); err == nil {
			bodyBytes = patched
		}
	}
	if targetNodeID != "" {
		n, useRemote, status, err := h.resolveExplicitTargetNode(targetNodeID, write, false)
		return n, useRemote, bodyBytes, overrideQuery, status, err
	}
	n, useRemote, pErr := h.resolveTargetNode("", write)
	if pErr != nil {
		return NodeConfig{}, false, bodyBytes, overrideQuery, http.StatusForbidden, pErr
	}
	return n, useRemote, bodyBytes, overrideQuery, 0, nil
}

func (h *Hub) handleConfigSyncExtensionRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	isWrite := r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
	var bodyBytes []byte
	var rawMap map[string]any
	if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, 512*1024))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		if len(bodyBytes) > 0 {
			_ = json.Unmarshal(bodyBytes, &rawMap)
		}
	}
	targetNodeID, bodyModified, overrideQuery := extractNodeHintFromQueryOrMap(r, rawMap)
	if bodyModified && rawMap != nil {
		if patched, err := json.Marshal(rawMap); err == nil {
			bodyBytes = patched
		}
	}
	if bodyBytes != nil {
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		r.ContentLength = int64(len(bodyBytes))
	}

	var (
		remoteNode NodeConfig
		useRemote  bool
	)
	if targetNodeID != "" {
		var status int
		var err error
		remoteNode, useRemote, status, err = h.resolveExplicitTargetNode(targetNodeID, isWrite, false)
		if err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
	} else {
		var pErr error
		remoteNode, useRemote, pErr = h.resolveTargetNode("", isWrite)
		if pErr != nil {
			writeJSONError(w, http.StatusForbidden, pErr.Error())
			return
		}
	}

	if !useRemote {
		local.ServeHTTP(w, r)
		return
	}
	var inspect func(statusCode int, _ []byte)
	if isWrite {
		inspect = func(statusCode int, _ []byte) {
			if statusCode >= 200 && statusCode < 300 {
				h.BumpEvents()
			}
		}
	}
	h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, bodyBytes, inspect)
}

func (h *Hub) handleDiagnosticLogsRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	targetNodeID := firstNonEmpty(r.URL.Query().Get("node"), r.URL.Query().Get(nodeURIQueryParam))
	overrideQuery := stripNodeQueryParams(r)

	// ?node=local serves Hub diagnostics logs even in headless mode.
	if strings.EqualFold(targetNodeID, LocalNodeID) {
		local.ServeHTTP(w, r)
		return
	}
	if targetNodeID != "" {
		remoteNode, useRemote, status, err := h.resolveExplicitTargetNode(targetNodeID, false, true)
		if err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
		if !useRemote {
			local.ServeHTTP(w, r)
			return
		}
		h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, nil, nil)
		return
	}

	remoteNode, useRemote, pErr := h.resolveTargetNode("", false)
	if pErr != nil {
		writeJSONError(w, http.StatusForbidden, pErr.Error())
		return
	}
	if !useRemote {
		local.ServeHTTP(w, r)
		return
	}
	h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, nil, nil)
}

func (h *Hub) handleArtifactSnapshotsRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var bodyBytes []byte
	var rawMap map[string]any
	if r.Body != nil && r.Method == http.MethodPost {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, 64*1024))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		if len(bodyBytes) > 0 {
			_ = json.Unmarshal(bodyBytes, &rawMap)
		}
	}

	targetNodeID, bodyModified, overrideQuery := extractNodeHintFromQueryOrMap(r, rawMap)
	uriHintNodeID := ""
	cascadeID := extractCascadeIDFromQuery(r.URL.Query())
	var candidatePaths []string

	q := r.URL.Query()
	queryModified := overrideQuery != nil
	for _, key := range []string{"artifactUri", "uri"} {
		if rawVal := strings.TrimSpace(q.Get(key)); rawVal != "" {
			if nid, clean, ok := h.decodeNodePathForRequest(rawVal, targetNodeID != "" || uriHintNodeID != ""); ok {
				if uriHintNodeID == "" {
					uriHintNodeID = nid
				}
				q.Set(key, clean)
				queryModified = true
				rawVal = clean
			}
			if clean, nid, ok := StripNodeHintFromURI(rawVal); ok {
				if uriHintNodeID == "" {
					uriHintNodeID = nid
				}
				q.Set(key, clean)
				queryModified = true
				rawVal = clean
			}
			candidatePaths = append(candidatePaths, rawVal)
		}
	}
	if queryModified {
		enc := q.Encode()
		overrideQuery = &enc
		r.URL.RawQuery = enc
	}

	if rawMap != nil {
		if cascadeID == "" {
			cascadeID = extractCascadeIDFromMap(rawMap)
		}
		for _, field := range []string{"artifactUri", "uri"} {
			if rawVal := stringField(rawMap, field); rawVal != "" {
				if nid, clean, ok := h.decodeNodePathForRequest(rawVal, targetNodeID != "" || uriHintNodeID != ""); ok {
					if uriHintNodeID == "" {
						uriHintNodeID = nid
					}
					rawMap[field] = clean
					bodyModified = true
					rawVal = clean
				}
				if clean, nid, ok := StripNodeHintFromURI(rawVal); ok {
					if uriHintNodeID == "" {
						uriHintNodeID = nid
					}
					rawMap[field] = clean
					bodyModified = true
					rawVal = clean
				}
				candidatePaths = append(candidatePaths, rawVal)
			}
		}
		if bodyModified {
			if patched, err := json.Marshal(rawMap); err == nil {
				bodyBytes = patched
			}
		}
	}
	if bodyBytes != nil {
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		r.ContentLength = int64(len(bodyBytes))
	}

	if h.ext != nil && cascadeID != "" {
		if cached := h.ext.lookupCascadeWorkspaces(cascadeID); len(cached) > 0 {
			candidatePaths = append(candidatePaths, cached...)
		}
	}

	var (
		remoteNode NodeConfig
		useRemote  bool
	)
	if targetNodeID != "" {
		var status int
		var err error
		remoteNode, useRemote, status, err = h.resolveExplicitTargetNode(targetNodeID, false, false, candidatePaths...)
		if err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
	} else if uriHintNodeID != "" {
		var status int
		var err error
		remoteNode, useRemote, status, err = h.resolveExplicitTargetNode(uriHintNodeID, false, false, candidatePaths...)
		if err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
	} else {
		resolvedID := ""
		if cascadeID != "" {
			var found bool
			resolvedID, found = h.lookupCascadeNode(cascadeID)
			if !found && len(h.filteredRemoteNodes()) > 0 {
				h.refreshCascadeIndexQuick(r.Context())
				resolvedID, found = h.lookupCascadeNode(cascadeID)
				if !found {
					resolvedID, found = h.probeHiddenCascadeNode(r.Context(), cascadeID)
				}
			}
			if !found && !h.opts.Headless && local != nil {
				if h.probeLocalCascade(r.Context(), local, cascadeID) {
					resolvedID = LocalNodeID
					found = true
					h.indexCascade(cascadeID, LocalNodeID)
				}
			}
			if !found || resolvedID == "" {
				writeJSONError(w, http.StatusNotFound, fmt.Sprintf("cascade not found: %s", cascadeID))
				return
			}
		}
		var status int
		var pErr error
		if resolvedID != "" {
			remoteNode, useRemote, status, pErr = h.resolveExplicitTargetNode(resolvedID, false, false, candidatePaths...)
		} else {
			remoteNode, useRemote, pErr = h.resolveTargetNode("", false, candidatePaths...)
			status = http.StatusForbidden
		}
		if pErr != nil {
			writeJSONError(w, status, pErr.Error())
			return
		}
	}

	if useRemote && h.ext != nil {
		if err := h.ext.checkWorktreePRRemotePolicy(r.Context(), remoteNode, false, r.URL.Query(), rawMap, candidatePaths); err != nil {
			writeJSONError(w, http.StatusForbidden, err.Error())
			return
		}
	}

	if !useRemote {
		local.ServeHTTP(w, r)
		return
	}
	h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, bodyBytes, nil)
}

func (h *Hub) handleDesktopUpdateRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	isWrite := r.URL.Path == "/gateway/desktop/update/apply"
	var bodyBytes []byte
	var rawMap map[string]any
	if r.Body != nil && r.Method == http.MethodPost {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, 32*1024))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		if len(bodyBytes) > 0 {
			_ = json.Unmarshal(bodyBytes, &rawMap)
		}
	}

	targetNodeID, bodyModified, overrideQuery := extractNodeHintFromQueryOrMap(r, rawMap)
	if bodyModified && rawMap != nil {
		if patched, err := json.Marshal(rawMap); err == nil {
			bodyBytes = patched
		}
	}
	if bodyBytes != nil {
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		r.ContentLength = int64(len(bodyBytes))
	}

	var (
		remoteNode NodeConfig
		useRemote  bool
	)
	if targetNodeID != "" {
		var status int
		var err error
		remoteNode, useRemote, status, err = h.resolveExplicitTargetNode(targetNodeID, isWrite, false)
		if err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
	} else {
		var pErr error
		remoteNode, useRemote, pErr = h.resolveTargetNode("", isWrite)
		if pErr != nil {
			writeJSONError(w, http.StatusForbidden, pErr.Error())
			return
		}
	}

	if !useRemote {
		local.ServeHTTP(w, r)
		return
	}
	var inspect func(statusCode int, _ []byte)
	if isWrite {
		inspect = func(statusCode int, _ []byte) {
			if statusCode >= 200 && statusCode < 300 {
				h.BumpEvents()
			}
		}
	}
	h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, bodyBytes, inspect)
}

func (h *Hub) onCascadeProceedDismissed(respBody []byte, fallbackCascadeID string) {
	var parsed struct {
		CascadeID       string `json:"cascadeId"`
		DismissedAtStep int    `json:"dismissedAtStep"`
	}
	_ = json.Unmarshal(respBody, &parsed)
	cid := firstNonEmpty(strings.TrimSpace(parsed.CascadeID), strings.TrimSpace(fallbackCascadeID))
	if cid != "" && h.opts.Notifier != nil {
		go h.opts.Notifier.OnCascadeAlertCleared(cid, fmt.Sprintf("proceed:%d", parsed.DismissedAtStep), "COMPLETED")
	}
	h.BumpEvents()
}

func (e *hubExtensions) indexCascadeWorkspaces(cascadeID string, uris ...string) {
	if e == nil || strings.TrimSpace(cascadeID) == "" || len(uris) == 0 {
		return
	}
	cleaned := make([]string, 0, len(uris))
	seen := make(map[string]struct{})
	for _, u := range uris {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		cleaned = append(cleaned, u)
	}
	if len(cleaned) == 0 {
		return
	}
	e.mu.Lock()
	e.cascadeWorkspaces[cascadeID] = cleaned
	e.mu.Unlock()
}

func (e *hubExtensions) lookupCascadeWorkspaces(cascadeID string) []string {
	if e == nil || strings.TrimSpace(cascadeID) == "" {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	src := e.cascadeWorkspaces[cascadeID]
	if len(src) == 0 {
		return nil
	}
	out := make([]string, len(src))
	copy(out, src)
	return out
}

func extractWorkspacesFromSummaryMap(summary map[string]any) []string {
	if summary == nil {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		u := strings.TrimSpace(raw)
		if u == "" {
			return
		}
		if _, ok := seen[u]; ok {
			return
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	addSlice := func(v any) {
		switch xs := v.(type) {
		case []any:
			for _, item := range xs {
				if s, ok := item.(string); ok {
					add(s)
				}
			}
		case []string:
			for _, s := range xs {
				add(s)
			}
		}
	}
	addWorkspaces := func(v any) {
		if workspaces, ok := v.([]any); ok {
			for _, ws := range workspaces {
				if wm, ok := ws.(map[string]any); ok {
					if u, _ := wm["workspaceFolderAbsoluteUri"].(string); u != "" {
						add(u)
					}
					if u, _ := wm["workspaceUri"].(string); u != "" {
						add(u)
					}
				}
			}
		}
	}

	addSlice(summary["workspaceUris"])
	addWorkspaces(summary["workspaces"])
	for _, metaKey := range []string{"trajectoryMetadata", "metadata"} {
		if meta, ok := summary[metaKey].(map[string]any); ok {
			addSlice(meta["workspaceUris"])
			addWorkspaces(meta["workspaces"])
		}
	}
	return out
}

func (e *hubExtensions) prepareWorktreePRRouting(ctx context.Context, local http.Handler, targetNodeID string, q url.Values, rawMap map[string]any, candidatePaths []string) (string, []string, string) {
	cid := firstNonEmpty(extractCascadeIDFromQuery(q), extractCascadeIDFromMap(rawMap))
	if cid == "" {
		return targetNodeID, candidatePaths, ""
	}
	if targetNodeID == "" && e != nil && e.hub != nil {
		if nid, ok := e.hub.lookupCascadeNode(cid); ok {
			targetNodeID = nid
		} else {
			if len(e.hub.filteredRemoteNodes()) > 0 {
				e.hub.refreshCascadeIndexQuick(ctx)
				if nid, ok := e.hub.lookupCascadeNode(cid); ok {
					targetNodeID = nid
				} else if nid, ok := e.hub.probeHiddenCascadeNode(ctx, cid); ok {
					targetNodeID = nid
				}
			}
			if targetNodeID == "" && !e.hub.opts.Headless && local != nil {
				if e.hub.probeLocalCascade(ctx, local, cid) {
					targetNodeID = LocalNodeID
					e.hub.indexCascade(cid, LocalNodeID)
				}
			}
		}
		if targetNodeID == "" {
			return "", candidatePaths, cid
		}
	}
	if cached := e.lookupCascadeWorkspaces(cid); len(cached) > 0 {
		candidatePaths = append(candidatePaths, cached...)
	}
	return targetNodeID, candidatePaths, ""
}

func (e *hubExtensions) checkWorktreePRRemotePolicy(ctx context.Context, node NodeConfig, write bool, q url.Values, rawMap map[string]any, candidatePaths []string) error {
	if e == nil || e.hub == nil || len(node.DenyPaths) == 0 {
		return nil
	}
	if len(candidatePaths) > 0 {
		if err := e.hub.checkNodePolicy(node, write, candidatePaths...); err != nil {
			return err
		}
	}
	var cids []string
	addCID := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		for _, existing := range cids {
			if existing == v {
				return
			}
		}
		cids = append(cids, v)
	}
	addCID(extractCascadeIDFromQuery(q))
	for _, cid := range extractAllCascadeIDsFromMap(rawMap) {
		addCID(cid)
	}
	if len(cids) == 0 {
		return nil
	}

	client, timeout, ok := e.hub.cascadeProbeClientAndTimeout(node, e.hub.listTimeout)
	if !ok || client == nil {
		return fmt.Errorf("cannot verify DenyPaths policy on %s: node tunnel unavailable", node.Name)
	}

	var trajSummaries map[string]map[string]any
	trajFetched := false
	trajListOK := false
	for _, cid := range cids {
		if cached := e.lookupCascadeWorkspaces(cid); len(cached) > 0 {
			if err := e.hub.checkNodePolicy(node, write, cached...); err != nil {
				return err
			}
			continue
		}

		// Fallback: fetch cascade workspaces from the owning remote node so DenyPaths cannot be bypassed
		// even when the caller supplies a decoy workspaceUri/repoPath and the Hub has not yet cached workspaces.
		var uris []string
		if !trajFetched {
			trajFetched = true
			actx, acancel := context.WithTimeout(ctx, timeout)
			code, _, body, err := e.hub.doNodeRequest(
				actx, client, node, http.MethodPost,
				"/api/exa.language_server_pb.LanguageServerService/GetAllCascadeTrajectories",
				"", []byte("{}"), "application/json",
			)
			acancel()
			if err == nil && code == http.StatusOK {
				var env struct {
					TrajectorySummaries map[string]map[string]any `json:"trajectorySummaries"`
				}
				if json.Unmarshal(body, &env) == nil {
					trajSummaries = env.TrajectorySummaries
					trajListOK = true
				}
			}
		}
		sum := trajSummaries[cid]
		summaryFound := trajListOK && len(sum) > 0
		if summaryFound {
			uris = extractWorkspacesFromSummaryMap(sum)
		}

		trajFound := false
		if len(uris) == 0 {
			reqBody, _ := json.Marshal(map[string]any{"cascadeId": cid})
			tctx, tcancel := context.WithTimeout(ctx, timeout)
			code2, _, body2, err2 := e.hub.doNodeRequest(
				tctx, client, node, http.MethodPost,
				"/api/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory",
				"", reqBody, "application/json",
			)
			tcancel()
			if err2 == nil && code2 == http.StatusOK {
				var parsed map[string]any
				if json.Unmarshal(body2, &parsed) == nil && parsed != nil {
					uris = append(uris, extractWorkspacesFromSummaryMap(parsed)...)
					if traj, ok := parsed["trajectory"].(map[string]any); ok && len(traj) > 0 {
						trajFound = true
						uris = append(uris, extractWorkspacesFromSummaryMap(traj)...)
						if meta, ok := traj["metadata"].(map[string]any); ok && len(meta) > 0 {
							uris = append(uris, extractWorkspacesFromSummaryMap(map[string]any{"trajectoryMetadata": meta, "workspaces": meta["workspaces"]})...)
						}
					}
					if sumObj, ok := parsed["summary"].(map[string]any); ok && len(sumObj) > 0 {
						trajFound = true
						uris = append(uris, extractWorkspacesFromSummaryMap(sumObj)...)
					}
				}
			}
		}

		if len(uris) > 0 {
			e.indexCascadeWorkspaces(cid, uris...)
			if err := e.hub.checkNodePolicy(node, write, uris...); err != nil {
				return err
			}
			continue
		}
		if !summaryFound && !trajFound {
			return fmt.Errorf("cannot verify DenyPaths policy on %s for cascade %s: workspace lookup failed", node.Name, cid)
		}
	}
	return nil
}

// =========================================================================
// Bug 4 & Bug 5 Helpers: Unified Cascade Response Inspector, Creation Focus Tee,
// Per-Device Focus Tracking, & /gateway/slash-commands Focus / Aggregation
// =========================================================================

type cascadeResponseHooks struct {
	onStatus    func(statusCode int)
	inspectBody func(statusCode int, respBody []byte)
}

type statusHookResponseWriter struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
}

func (s *statusHookResponseWriter) WriteHeader(code int) {
	if !s.wroteHeader {
		s.statusCode = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusHookResponseWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (h *Hub) buildCascadeResponseHooks(r *http.Request, targetNodeID, reqPath, cascadeID string, isRemote bool) cascadeResponseHooks {
	switch {
	case isRPCMethod(reqPath, "DeleteCascadeTrajectory"):
		return cascadeResponseHooks{
			onStatus: func(statusCode int) {
				if statusCode >= 200 && statusCode < 300 {
					if cascadeID != "" {
						h.removeCascade(cascadeID)
						if h.ext != nil {
							h.ext.clearDeviceFocusForCascade(cascadeID)
						}
					}
					h.BumpEvents()
				}
			},
		}
	case reqPath == "/gateway/cascade/fork" || reqPath == "/gateway/btw/start":
		return cascadeResponseHooks{
			inspectBody: func(statusCode int, respBody []byte) {
				if statusCode >= 200 && statusCode < 300 {
					if newCID := extractNewCascadeIDFromResponse(respBody); newCID != "" {
						h.indexCascadeIfUnownedOrSame(newCID, targetNodeID)
						if h.ext != nil && r != nil {
							h.ext.recordDeviceFocus(r, targetNodeID, newCID)
						}
					}
					h.BumpEvents()
				}
			},
		}
	case reqPath == "/gateway/btw/list":
		return cascadeResponseHooks{
			inspectBody: func(statusCode int, respBody []byte) {
				if statusCode >= 200 && statusCode < 300 {
					h.indexBtwListResponse(targetNodeID, respBody)
				}
			},
		}
	case isRemote && reqPath == "/gateway/cascade/proceed/dismiss":
		return cascadeResponseHooks{
			inspectBody: func(statusCode int, respBody []byte) {
				if statusCode >= 200 && statusCode < 300 {
					h.onCascadeProceedDismissed(respBody, cascadeID)
				}
			},
		}
	case isRemote && r != nil && r.Method == http.MethodPost && !isReadOnlyHubRPC(reqPath):
		return cascadeResponseHooks{
			onStatus: func(statusCode int) {
				if statusCode >= 200 && statusCode < 300 {
					h.BumpEvents()
				}
			},
		}
	default:
		return cascadeResponseHooks{}
	}
}

func (h *Hub) indexBtwListResponse(targetNodeID string, respBody []byte) {
	if targetNodeID == "" || len(bytes.TrimSpace(respBody)) == 0 {
		return
	}
	var env struct {
		ParentCascadeID      string `json:"parentCascadeId"`
		ParentCascadeIDSnake string `json:"parent_cascade_id"`
		Items                []struct {
			CascadeID            string `json:"cascadeId"`
			CascadeIDSnake       string `json:"cascade_id"`
			ParentCascadeID      string `json:"parentCascadeId"`
			ParentCascadeIDSnake string `json:"parent_cascade_id"`
		} `json:"items"`
	}
	if json.Unmarshal(respBody, &env) != nil {
		return
	}
	if parentCID := firstNonEmpty(env.ParentCascadeID, env.ParentCascadeIDSnake); parentCID != "" {
		h.indexCascadeIfUnownedOrSame(parentCID, targetNodeID)
	}
	for _, item := range env.Items {
		if cid := firstNonEmpty(item.CascadeID, item.CascadeIDSnake); cid != "" {
			h.indexCascadeIfUnownedOrSame(cid, targetNodeID)
		}
		if pcid := firstNonEmpty(item.ParentCascadeID, item.ParentCascadeIDSnake); pcid != "" {
			h.indexCascadeIfUnownedOrSame(pcid, targetNodeID)
		}
	}
}

type creationFocusTeeWriter struct {
	w      http.ResponseWriter
	status int
	buf    bytes.Buffer
}

func (t *creationFocusTeeWriter) Header() http.Header {
	return t.w.Header()
}

func (t *creationFocusTeeWriter) WriteHeader(code int) {
	if t.status == 0 {
		t.status = code
	}
	t.w.WriteHeader(code)
}

func (t *creationFocusTeeWriter) Write(p []byte) (int, error) {
	if t.status == 0 {
		t.status = http.StatusOK
	}
	if remain := 64*1024 - t.buf.Len(); remain > 0 {
		if len(p) <= remain {
			t.buf.Write(p)
		} else {
			t.buf.Write(p[:remain])
		}
	}
	return t.w.Write(p)
}

func (t *creationFocusTeeWriter) Flush() {
	if f, ok := t.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (h *Hub) wrapCreationFocusTee(w http.ResponseWriter, r *http.Request, local http.Handler) {
	tee := &creationFocusTeeWriter{w: w}
	h.handleWorkspaceOrCreationRoute(tee, r, local)
	if h.ext != nil && tee.status >= 200 && tee.status < 300 {
		if cid := extractNewCascadeIDFromResponse(tee.buf.Bytes()); cid != "" {
			if nid, ok := h.lookupCascadeNode(cid); ok && nid != "" {
				h.ext.recordDeviceFocus(r, nid, cid)
			}
		}
	}
}

func (e *hubExtensions) deviceFocusKey(r *http.Request) string {
	if r == nil {
		return "_default"
	}
	if dev, ok := auth.DeviceFromContext(r.Context()); ok && dev != nil {
		if id := strings.TrimSpace(dev.DeviceID); id != "" && id != "admin-local" && !strings.HasPrefix(id, "lan-") {
			return id
		}
		if tok := strings.TrimSpace(auth.BearerToken(r)); tok != "" {
			sum := sha256.Sum256([]byte(tok))
			return "tok:" + hex.EncodeToString(sum[:8])
		}
		if id := strings.TrimSpace(dev.DeviceID); id != "" {
			return id
		}
	}
	if tok := strings.TrimSpace(auth.BearerToken(r)); tok != "" {
		sum := sha256.Sum256([]byte(tok))
		return "tok:" + hex.EncodeToString(sum[:8])
	}
	ip := strings.TrimSpace(auth.ExtractClientIP(r))
	if ip == "" {
		return "_default"
	}
	return "_anon:" + ip
}

func (e *hubExtensions) recordDeviceFocus(r *http.Request, nodeID, cascadeID string) {
	if e == nil {
		return
	}
	nid := strings.TrimSpace(nodeID)
	cid := strings.TrimSpace(cascadeID)
	if nid == "" || cid == "" {
		return
	}
	key := e.deviceFocusKey(r)
	now := time.Now()

	e.focusMu.Lock()
	defer e.focusMu.Unlock()

	for k, v := range e.deviceFocus {
		if now.Sub(v.updatedAt) > deviceFocusTTL {
			delete(e.deviceFocus, k)
		}
	}
	if _, exists := e.deviceFocus[key]; !exists && len(e.deviceFocus) >= maxTrackedDeviceFocus {
		oldestKey := ""
		var oldestTime time.Time
		for k, v := range e.deviceFocus {
			if oldestKey == "" || v.updatedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.updatedAt
			}
		}
		if oldestKey != "" {
			delete(e.deviceFocus, oldestKey)
		}
	}
	e.deviceFocus[key] = deviceFocusEntry{
		nodeID:    nid,
		cascadeID: cid,
		updatedAt: now,
	}
}

func (e *hubExtensions) lookupDeviceFocus(r *http.Request) (string, bool) {
	if e == nil || e.hub == nil {
		return "", false
	}
	key := e.deviceFocusKey(r)
	e.focusMu.RLock()
	entry, ok := e.deviceFocus[key]
	e.focusMu.RUnlock()
	if !ok || time.Since(entry.updatedAt) > deviceFocusTTL {
		return "", false
	}
	h := e.hub
	if entry.nodeID == LocalNodeID {
		if h.opts.Headless || !h.activeFilterMatches(LocalNodeID, h.localNodeDisplayName()) {
			return "", false
		}
		if h.opts.Inspector != nil && !h.localLSHealthy() {
			return "", false
		}
		return LocalNodeID, true
	}
	n, exists := h.store.GetNode(entry.nodeID)
	if !exists || !n.Enabled || !h.activeFilterMatches(n.ID, n.Name) {
		return "", false
	}
	if h.isTunnelNode(n) && (h.tunnels == nil || !h.tunnels.IsConnected(n.ID)) {
		return "", false
	}
	h.stateMu.RLock()
	st, hasSt := h.nodeStates[n.ID]
	h.stateMu.RUnlock()
	if hasSt && !st.Online {
		return "", false
	}
	return n.ID, true
}

func (e *hubExtensions) clearDeviceFocusForCascade(cascadeID string) {
	if e == nil {
		return
	}
	cid := strings.TrimSpace(cascadeID)
	if cid == "" {
		return
	}
	e.focusMu.Lock()
	for k, v := range e.deviceFocus {
		if v.cascadeID == cid {
			delete(e.deviceFocus, k)
		}
	}
	e.focusMu.Unlock()
}

func (e *hubExtensions) clearDeviceFocusForNode(nodeID string) {
	if e == nil {
		return
	}
	nid := strings.TrimSpace(nodeID)
	if nid == "" {
		return
	}
	e.focusMu.Lock()
	for k, v := range e.deviceFocus {
		if v.nodeID == nid {
			delete(e.deviceFocus, k)
		}
	}
	e.focusMu.Unlock()
}

func (h *Hub) handleSlashCommandsRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var bodyBytes []byte
	var rawMap map[string]any
	if r.Body != nil && r.Method == http.MethodPost {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, 64*1024))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		r.ContentLength = int64(len(bodyBytes))
		if len(bytes.TrimSpace(bodyBytes)) > 0 {
			_ = json.Unmarshal(bodyBytes, &rawMap)
		}
	}

	targetNodeID, bodyModified, overrideQuery := extractNodeHintFromQueryOrMap(r, rawMap)
	if bodyModified && rawMap != nil {
		if patched, err := json.Marshal(rawMap); err == nil {
			bodyBytes = patched
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			r.ContentLength = int64(len(bodyBytes))
		}
	}
	cascadeID := firstNonEmpty(extractCascadeIDFromQuery(r.URL.Query()), extractCascadeIDFromMap(rawMap))
	refresh := r.URL.Query().Get("refresh") == "1"
	uiLang := r.Header.Get("Accept-Language")

	// 1. Explicit ?node= / ?mgy_node= / body nodeId (fail-closed)
	if targetNodeID != "" {
		remoteNode, useRemote, status, err := h.resolveExplicitTargetNode(targetNodeID, false, false)
		if err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
		if !useRemote {
			local.ServeHTTP(w, r)
			return
		}
		if h.isTunnelNode(remoteNode) && (h.tunnels == nil || !h.tunnels.IsConnected(remoteNode.ID)) {
			writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("node %s reverse tunnel disconnected", remoteNode.Name))
			return
		}
		h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, bodyBytes, nil)
		return
	}

	// 2. Explicit cascadeId (query or body) — fail closed
	if cascadeID != "" {
		nid, found := h.lookupCascadeNode(cascadeID)
		if !found && len(h.filteredRemoteNodes()) > 0 {
			h.refreshCascadeIndexQuick(r.Context())
			nid, found = h.lookupCascadeNode(cascadeID)
			if !found {
				nid, found = h.probeHiddenCascadeNode(r.Context(), cascadeID)
			}
		}
		if !found && !h.opts.Headless && local != nil {
			if h.probeLocalCascade(r.Context(), local, cascadeID) {
				nid = LocalNodeID
				found = true
				h.indexCascade(cascadeID, LocalNodeID)
			}
		}
		if !found || nid == "" {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("cascade not found: %s", cascadeID))
			return
		}
		if nid == LocalNodeID {
			if h.opts.Headless {
				writeJSONError(w, http.StatusNotFound, "local node unavailable in headless hub mode")
				return
			}
			local.ServeHTTP(w, r)
			return
		}
		n, ok := h.store.GetNode(nid)
		if !ok {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("node %s for cascade %s not found", nid, cascadeID))
			return
		}
		if !n.Enabled {
			writeJSONError(w, http.StatusForbidden, fmt.Sprintf("node %s is disabled", n.Name))
			return
		}
		if h.isTunnelNode(n) && (h.tunnels == nil || !h.tunnels.IsConnected(n.ID)) {
			writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("node %s reverse tunnel disconnected", n.Name))
			return
		}
		h.forwardHTTPToNode(w, r, n, "", overrideQuery, bodyBytes, nil)
		return
	}

	// 3. Single-node ActiveFilter
	if f := h.store.ActiveFilter(); f != "" {
		if strings.EqualFold(f, LocalNodeID) || strings.EqualFold(f, h.localNodeDisplayName()) {
			if h.opts.Headless {
				writeJSONError(w, http.StatusServiceUnavailable, "local node unavailable in headless hub mode")
				return
			}
			local.ServeHTTP(w, r)
			return
		}
		if n, ok := h.store.GetNode(f); ok && n.Enabled {
			if h.isTunnelNode(n) && (h.tunnels == nil || !h.tunnels.IsConnected(n.ID)) {
				writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("node %s reverse tunnel disconnected", n.Name))
				return
			}
			h.forwardHTTPToNode(w, r, n, "", overrideQuery, bodyBytes, nil)
			return
		}
	}

	// 4. Per-device active focus (falls through to aggregation if focused node fails/offline)
	if h.ext != nil {
		if focusNodeID, ok := h.ext.lookupDeviceFocus(r); ok {
			if focusNodeID == LocalNodeID {
				if resp, err := h.fetchLocalSlashCommands(r.Context(), local, refresh, uiLang); err == nil {
					writeJSON(w, http.StatusOK, resp)
					return
				}
			} else if n, exists := h.store.GetNode(focusNodeID); exists && n.Enabled {
				if resp, err := h.fetchRemoteSlashCommands(r.Context(), n, refresh, uiLang); err == nil {
					writeJSON(w, http.StatusOK, resp)
					return
				}
			}
		}
	}

	// 5. Unfocused multi-node aggregation
	if !h.isMultiNode() && !h.opts.Headless && local != nil {
		local.ServeHTTP(w, r)
		return
	}
	h.handleAggregatedSlashCommands(w, r, local, refresh, uiLang)
}

func (h *Hub) fetchLocalSlashCommands(ctx context.Context, local http.Handler, refresh bool, uiLang string) (proxy.SlashCommandsResponse, error) {
	if local == nil || h.opts.Headless {
		return proxy.SlashCommandsResponse{}, fmt.Errorf("local handler unavailable")
	}
	target := "/gateway/slash-commands"
	if refresh {
		target += "?refresh=1"
	}
	req := httptest.NewRequest(http.MethodGet, target, nil).WithContext(ctx)
	req.Header.Set(HeaderHubForwarded, "1")
	if strings.TrimSpace(uiLang) != "" {
		req.Header.Set("Accept-Language", uiLang)
	}
	rec := httptest.NewRecorder()
	local.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return proxy.SlashCommandsResponse{}, fmt.Errorf("local slash-commands status %d", rec.Code)
	}
	var resp proxy.SlashCommandsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		return proxy.SlashCommandsResponse{}, err
	}
	if resp.Commands == nil {
		resp.Commands = []proxy.SlashCommandOption{}
	}
	return resp, nil
}

func (h *Hub) fetchRemoteSlashCommands(ctx context.Context, node NodeConfig, refresh bool, uiLang string) (proxy.SlashCommandsResponse, error) {
	if h.isTunnelNode(node) && (h.tunnels == nil || !h.tunnels.IsConnected(node.ID)) {
		return proxy.SlashCommandsResponse{}, fmt.Errorf("tunnel disconnected")
	}
	rawQuery := ""
	if refresh {
		rawQuery = "refresh=1"
	}
	targetURL, err := buildNodeURL(node.BaseURL, "/gateway/slash-commands", rawQuery)
	if err != nil {
		return proxy.SlashCommandsResponse{}, err
	}
	timeout := h.listTimeout
	if timeout < 5*time.Second {
		timeout = 5 * time.Second
	}
	if h.isTunnelNode(node) {
		if t := 3 * h.listTimeout; t > timeout {
			timeout = t
		}
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return proxy.SlashCommandsResponse{}, err
	}
	h.applyNodeHeaders(req.Header, nil, node)
	if strings.TrimSpace(uiLang) != "" {
		req.Header.Set("Accept-Language", uiLang)
	}
	client := h.rpcClient
	if client == nil {
		client = h.listClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return proxy.SlashCommandsResponse{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return proxy.SlashCommandsResponse{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return proxy.SlashCommandsResponse{}, fmt.Errorf("remote slash-commands status %d", resp.StatusCode)
	}
	var out proxy.SlashCommandsResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return proxy.SlashCommandsResponse{}, err
	}
	if out.Commands == nil {
		out.Commands = []proxy.SlashCommandOption{}
	}
	return out, nil
}

func (h *Hub) handleAggregatedSlashCommands(w http.ResponseWriter, r *http.Request, local http.Handler, refresh bool, uiLang string) {
	type slashSourceResp struct {
		isLocal  bool
		nodeName string
		commands []proxy.SlashCommandOption
	}

	var results []slashSourceResp
	var mu sync.Mutex
	var wg sync.WaitGroup

	if h.includeLocalInAggregation() && local != nil && (h.opts.Inspector == nil || h.localLSHealthy()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := h.fetchLocalSlashCommands(r.Context(), local, refresh, uiLang)
			if err == nil {
				mu.Lock()
				results = append(results, slashSourceResp{
					isLocal:  true,
					nodeName: h.localNodeDisplayName(),
					commands: resp.Commands,
				})
				mu.Unlock()
			}
		}()
	}

	remoteNodes := h.filteredRemoteNodes()
	for _, n := range remoteNodes {
		if h.isTunnelNode(n) && (h.tunnels == nil || !h.tunnels.IsConnected(n.ID)) {
			continue
		}
		h.stateMu.RLock()
		st, hasSt := h.nodeStates[n.ID]
		h.stateMu.RUnlock()
		if hasSt && !st.Online {
			continue
		}
		wg.Add(1)
		go func(node NodeConfig) {
			defer wg.Done()
			resp, err := h.fetchRemoteSlashCommands(r.Context(), node, refresh, uiLang)
			if err == nil {
				mu.Lock()
				results = append(results, slashSourceResp{
					isLocal:  false,
					nodeName: node.Name,
					commands: resp.Commands,
				})
				mu.Unlock()
			}
		}(n)
	}
	wg.Wait()

	if len(results) == 0 {
		writeJSONError(w, http.StatusServiceUnavailable, "no active Antigravity upstream")
		return
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].isLocal != results[j].isLocal {
			return results[i].isLocal
		}
		return results[i].nodeName < results[j].nodeName
	})

	type aggSlashEntry struct {
		opt       proxy.SlashCommandOption
		baseDesc  string
		nodeNames []string
		nodeSeen  map[string]bool
	}

	byName := make(map[string]*aggSlashEntry)
	for _, res := range results {
		for _, cmd := range res.commands {
			if strings.TrimSpace(cmd.Name) == "" {
				continue
			}
			ent, exists := byName[cmd.Name]
			if !exists {
				ent = &aggSlashEntry{
					opt:      cmd,
					baseDesc: strings.TrimSpace(cmd.Description),
					nodeSeen: make(map[string]bool),
				}
				byName[cmd.Name] = ent
			} else {
				if cmd.UsageCount > ent.opt.UsageCount {
					ent.opt.UsageCount = cmd.UsageCount
				}
				if ent.opt.Title == "" && cmd.Title != "" {
					ent.opt.Title = cmd.Title
				}
				if ent.baseDesc == "" && strings.TrimSpace(cmd.Description) != "" {
					ent.baseDesc = strings.TrimSpace(cmd.Description)
				}
				if ent.opt.Icon == "" && cmd.Icon != "" {
					ent.opt.Icon = cmd.Icon
				}
				if ent.opt.DefinitionPath == "" && cmd.DefinitionPath != "" {
					ent.opt.DefinitionPath = cmd.DefinitionPath
				}
				if !strings.EqualFold(ent.opt.Kind, "system") && strings.EqualFold(cmd.Kind, "system") {
					ent.opt.Kind = cmd.Kind
				}
			}
			if res.nodeName != "" && !ent.nodeSeen[res.nodeName] {
				ent.nodeSeen[res.nodeName] = true
				ent.nodeNames = append(ent.nodeNames, res.nodeName)
			}
		}
	}

	merged := make([]proxy.SlashCommandOption, 0, len(byName))
	for _, ent := range byName {
		opt := ent.opt
		if strings.EqualFold(opt.Kind, "system") {
			opt.Kind = "system"
			opt.Description = ent.baseDesc
		} else {
			if len(ent.nodeNames) > 0 {
				label := "[" + strings.Join(ent.nodeNames, ", ") + "]"
				if ent.baseDesc == "" {
					opt.Description = label
				} else if !strings.HasPrefix(ent.baseDesc, label) {
					opt.Description = label + " " + ent.baseDesc
				} else {
					opt.Description = ent.baseDesc
				}
			} else {
				opt.Description = ent.baseDesc
			}
		}
		merged = append(merged, opt)
	}

	sort.Slice(merged, func(i, j int) bool {
		si := merged[i].Kind == "system"
		sj := merged[j].Kind == "system"
		if si != sj {
			return si
		}
		return merged[i].Name < merged[j].Name
	})

	writeJSON(w, http.StatusOK, proxy.SlashCommandsResponse{Commands: merged})
}

// =========================================================================
// Task Metadata Policy, Subagent Recipient Extraction,
// and Hub-Side /gateway/rpc-mux Policy Enforcement
// =========================================================================

func extractCascadeIDForRequest(reqPath string, rawMap map[string]any) string {
	if rawMap == nil {
		return ""
	}
	if reqPath == "/gateway/subagent/message" {
		if recipient := stringField(rawMap, "recipient"); recipient != "" {
			return recipient
		}
	}
	return extractCascadeIDFromMap(rawMap)
}

func (e *hubExtensions) indexTaskMeta(taskID, nodeID, conversationID, logURI string) {
	if e == nil {
		return
	}
	tid := strings.TrimSpace(taskID)
	nid := strings.TrimSpace(nodeID)
	if tid == "" || nid == "" {
		return
	}
	e.mu.Lock()
	e.taskMeta[tid] = taskMetaEntry{
		nodeID:         nid,
		conversationID: strings.TrimSpace(conversationID),
		logURI:         strings.TrimSpace(logURI),
	}
	e.mu.Unlock()
}

func (e *hubExtensions) lookupTaskMeta(taskID string) (taskMetaEntry, bool) {
	if e == nil {
		return taskMetaEntry{}, false
	}
	tid := strings.TrimSpace(taskID)
	if tid == "" {
		return taskMetaEntry{}, false
	}
	e.mu.RLock()
	ent, ok := e.taskMeta[tid]
	e.mu.RUnlock()
	return ent, ok
}

func (h *Hub) resolveRemoteTaskMeta(ctx context.Context, node NodeConfig, taskID string) (taskMetaEntry, bool) {
	tid := strings.TrimSpace(taskID)
	if tid == "" {
		return taskMetaEntry{}, false
	}
	client, timeout, ok := h.cascadeProbeClientAndTimeout(node, h.listTimeout)
	if !ok || client == nil {
		return taskMetaEntry{}, false
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	code, _, respBody, err := h.doNodeRequest(pctx, client, node, http.MethodGet, "/gateway/tasks/background", "", nil, "")
	if err != nil || code != http.StatusOK {
		return taskMetaEntry{}, false
	}
	var env struct {
		Tasks []proxy.GlobalBackgroundTaskItem `json:"tasks"`
	}
	if json.Unmarshal(respBody, &env) != nil {
		return taskMetaEntry{}, false
	}
	var matched taskMetaEntry
	var found bool
	for _, t := range env.Tasks {
		if t.ConversationID != "" {
			h.indexCascadeIfUnownedOrSame(t.ConversationID, node.ID)
		}
		if t.TaskID != "" {
			if h.indexTaskIfUnownedOrSame(t.TaskID, node.ID) && h.ext != nil {
				h.ext.indexTaskMeta(t.TaskID, node.ID, t.ConversationID, t.LogURI)
			}
		}
		if t.LogURI != "" {
			h.indexTaskIfUnownedOrSame(t.LogURI, node.ID)
		}
		if t.TaskID == tid {
			matched = taskMetaEntry{
				nodeID:         node.ID,
				conversationID: strings.TrimSpace(t.ConversationID),
				logURI:         strings.TrimSpace(t.LogURI),
			}
			found = true
		}
	}
	return matched, found
}

func (h *Hub) refreshRemoteTaskIndex(ctx context.Context) {
	nodes := h.filteredRemoteNodes()
	var wg sync.WaitGroup
	for _, n := range nodes {
		if !n.Enabled {
			continue
		}
		client, timeout, ok := h.cascadeProbeClientAndTimeout(n, h.listTimeout)
		if !ok || client == nil {
			continue
		}
		wg.Add(1)
		go func(node NodeConfig, cli *http.Client, to time.Duration) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, to)
			defer cancel()
			code, _, respBody, err := h.doNodeRequest(pctx, cli, node, http.MethodGet, "/gateway/tasks/background", "", nil, "")
			if err != nil || code != http.StatusOK {
				return
			}
			var env struct {
				Tasks []proxy.GlobalBackgroundTaskItem `json:"tasks"`
			}
			if json.Unmarshal(respBody, &env) != nil {
				return
			}
			for _, t := range env.Tasks {
				if t.ConversationID != "" {
					h.indexCascadeIfUnownedOrSame(t.ConversationID, node.ID)
				}
				if t.TaskID != "" {
					if h.indexTaskIfUnownedOrSame(t.TaskID, node.ID) && h.ext != nil {
						h.ext.indexTaskMeta(t.TaskID, node.ID, t.ConversationID, t.LogURI)
					}
				}
				if t.LogURI != "" {
					h.indexTaskIfUnownedOrSame(t.LogURI, node.ID)
				}
			}
		}(n, client, timeout)
	}
	wg.Wait()
}

func (h *Hub) enforceRemoteTaskLogPolicy(
	ctx context.Context,
	node NodeConfig,
	taskID, cid, logURI string,
	q url.Values,
	rawMap map[string]any,
	candidatePaths []string,
) (int, error) {
	taskID = strings.TrimSpace(taskID)
	var meta taskMetaEntry
	var hasMeta bool
	if h.ext != nil && taskID != "" {
		if ent, ok := h.ext.lookupTaskMeta(taskID); ok && (ent.nodeID == "" || ent.nodeID == node.ID) {
			meta = ent
			hasMeta = true
		}
	}
	if len(node.DenyPaths) > 0 && taskID != "" && (!hasMeta || meta.conversationID == "" || meta.logURI == "") {
		if resolved, ok := h.resolveRemoteTaskMeta(ctx, node, taskID); ok {
			meta = resolved
			hasMeta = true
		} else if cid == "" && logURI == "" {
			return http.StatusForbidden, fmt.Errorf("cannot verify DenyPaths policy on %s for task %s: task lookup failed", node.Name, taskID)
		}
	}
	if hasMeta {
		if meta.logURI != "" {
			candidatePaths = append(candidatePaths, meta.logURI)
			if logURI == "" {
				logURI = meta.logURI
			}
		}
		if meta.conversationID != "" {
			if h.ext != nil {
				if cached := h.ext.lookupCascadeWorkspaces(meta.conversationID); len(cached) > 0 {
					candidatePaths = append(candidatePaths, cached...)
				}
			}
			if cid == "" {
				cid = meta.conversationID
			}
		}
	}
	if h.ext != nil && cid != "" {
		if cached := h.ext.lookupCascadeWorkspaces(cid); len(cached) > 0 {
			candidatePaths = append(candidatePaths, cached...)
		}
	}
	if err := h.checkNodePolicy(node, false, candidatePaths...); err != nil {
		return http.StatusForbidden, err
	}
	if h.ext != nil {
		policyMap := rawMap
		if cid != "" && extractCascadeIDFromMap(rawMap) == "" {
			cloned := make(map[string]any, len(rawMap)+1)
			for k, v := range rawMap {
				cloned[k] = v
			}
			cloned["conversationId"] = cid
			policyMap = cloned
		}
		if err := h.ext.checkWorktreePRRemotePolicy(ctx, node, false, q, policyMap, candidatePaths); err != nil {
			return http.StatusForbidden, err
		}
		if hasMeta && meta.conversationID != "" && meta.conversationID != cid && meta.conversationID != extractCascadeIDFromMap(policyMap) {
			metaMap := map[string]any{"conversationId": meta.conversationID}
			if err := h.ext.checkWorktreePRRemotePolicy(ctx, node, false, nil, metaMap, candidatePaths); err != nil {
				return http.StatusForbidden, err
			}
		}
	}
	return 0, nil
}

const (
	hubMuxOpOpen byte = 1
	hubMuxOpErr  byte = 7
)

var validHubRPCMuxPathRe = regexp.MustCompile(`^/(?:api/)?exa\.language_server_pb\.[A-Za-z0-9_.]+/[A-Za-z0-9_]+$`)

// isReadOnlyConnectRPCPath unifies read-only ConnectRPC method classification across BOTH
// HTTP forwarding (isReadOnlyHubRPC) and WebSocket multiplexing (isReadOnlyRPCMuxMethod).
func isReadOnlyConnectRPCPath(rpcPath string) bool {
	if !validHubRPCMuxPathRe.MatchString(rpcPath) {
		return false
	}
	idx := strings.LastIndex(rpcPath, "/")
	if idx < 0 || idx+1 >= len(rpcPath) {
		return false
	}
	method := rpcPath[idx+1:]
	for _, prefix := range []string{"Get", "List", "Read", "Search", "Fetch", "Subscribe", "JetboxSubscribe", "Watch"} {
		if strings.HasPrefix(method, prefix) {
			return true
		}
	}
	switch method {
	case "StreamAgentStateUpdates",
		"StreamCascadeReactiveUpdates",
		"StreamSearchCode",
		"StreamTerminalOutput",
		"ProjectUpdatesStream",
		"StatUri",
		"HasAuthToken",
		"CheckDevToolsActivePort",
		"ConvertTrajectoryToMarkdown",
		"JetboxReadAppState",
		"JetboxReadUserConfig":
		return true
	}
	return false
}

func isReadOnlyRPCMuxMethod(rpcPath string) bool {
	return isReadOnlyHubRPC(rpcPath) || isReadOnlyConnectRPCPath(rpcPath)
}

func decodeRPCMuxOpenBody(body []byte) map[string]any {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}
	var rawMap map[string]any
	if json.Unmarshal(trimmed, &rawMap) == nil && rawMap != nil {
		return rawMap
	}
	// Support Connect 5-byte length-prefixed JSON envelope: [flags:1][len:4 BE][json]
	if len(body) >= 5 && body[0] == 0 {
		frameLen := int(binary.BigEndian.Uint32(body[1:5]))
		if frameLen > 0 && 5+frameLen <= len(body) {
			if json.Unmarshal(body[5:5+frameLen], &rawMap) == nil && rawMap != nil {
				return rawMap
			}
		}
	}
	return nil
}

func extractAllCascadeIDsFromMap(m map[string]any) []string {
	if len(m) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]struct{}, 4)
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if _, exists := seen[v]; exists {
			return
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	var walk func(obj map[string]any)
	walk = func(obj map[string]any) {
		if len(obj) == 0 {
			return
		}
		for _, key := range []string{
			"cascadeId", "cascade_id", "conversationId", "conversation_id",
			"parentCascadeId", "parentConversationId", "rootCascadeId", "rootConversationId",
			"sideQuestionId", "sourceCascadeId", "recipient",
		} {
			if v, ok := obj[key].(string); ok {
				add(v)
			}
		}
		if calls, ok := obj["calls"].([]any); ok {
			for _, c := range calls {
				if cm, ok := c.(map[string]any); ok {
					if body, ok := cm["body"].(map[string]any); ok {
						walk(body)
					}
				}
			}
		}
	}
	walk(m)
	return out
}

func (h *Hub) authorizeRPCMuxOpen(ctx context.Context, node NodeConfig, payload []byte) string {
	if len(payload) < 4 {
		return "bad open frame"
	}
	jl := int(binary.BigEndian.Uint32(payload[:4]))
	if jl < 0 || 4+jl > len(payload) {
		return "bad open frame"
	}
	var meta struct {
		Path    string            `json:"path"`
		Headers map[string]string `json:"headers"`
	}
	if err := json.Unmarshal(payload[4:4+jl], &meta); err != nil {
		return "bad open metadata"
	}
	if !validHubRPCMuxPathRe.MatchString(meta.Path) || strings.Contains(meta.Path, "..") {
		return "path not allowed"
	}

	body := payload[4+jl:]
	rawMap := decodeRPCMuxOpenBody(body)
	isWrite := !isReadOnlyRPCMuxMethod(meta.Path)
	candidatePaths := extractCascadeCandidatePaths(nil, rawMap)

	if err := h.checkNodePolicy(node, isWrite, candidatePaths...); err != nil {
		return err.Error()
	}

	if len(node.DenyPaths) > 0 && rawMap == nil && len(bytes.TrimSpace(body)) > 0 {
		return fmt.Sprintf("cannot verify DenyPaths policy on %s: non-JSON rpc-mux payload", node.Name)
	}

	cids := extractAllCascadeIDsFromMap(rawMap)
	if len(cids) > 0 {
		refreshed := false
		for _, cid := range cids {
			ownerID, found := h.lookupCascadeNode(cid)
			if !found && len(h.filteredRemoteNodes()) > 0 {
				if !refreshed {
					refreshed = true
					h.refreshCascadeIndexQuick(ctx)
					ownerID, found = h.lookupCascadeNode(cid)
				}
				if !found {
					ownerID, found = h.probeHiddenCascadeNode(ctx, cid)
				}
			}
			if !found {
				return fmt.Sprintf("cascade not found: %s", cid)
			}
			if ownerID != node.ID {
				return fmt.Sprintf("cascade %s belongs to node %s, not %s", cid, ownerID, node.Name)
			}
		}
		if h.ext != nil {
			if err := h.ext.checkWorktreePRRemotePolicy(ctx, node, isWrite, nil, rawMap, candidatePaths); err != nil {
				return err.Error()
			}
		}
	}
	return ""
}

func writeHubRPCMuxError(conn *websocket.Conn, mu *sync.Mutex, streamID uint32, msg string) error {
	frame := make([]byte, 5+len(msg))
	frame[0] = hubMuxOpErr
	binary.BigEndian.PutUint32(frame[1:5], streamID)
	copy(frame[5:], msg)
	mu.Lock()
	defer mu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(hubWSWriteTimeout))
	return conn.WriteMessage(websocket.BinaryMessage, frame)
}

func (h *Hub) handleRPCMuxBridge(w http.ResponseWriter, r *http.Request, node NodeConfig) {
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" && !proxy.IsAllowedOrigin(origin, r.Host) {
		writeJSONError(w, http.StatusForbidden, "origin not allowed")
		return
	}
	upstreamURL, err := buildNodeWSURL(node.BaseURL, r.URL.Path, r.URL.RawQuery)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "invalid node ws url")
		return
	}

	dialHeader := make(http.Header)
	dialHeader.Set("User-Agent", "mgy-hub")
	dialHeader.Set(HeaderHubForwarded, "1")
	if node.Token != "" {
		dialHeader.Set(HeaderHubToken, node.Token)
		dialHeader.Set("Authorization", "Bearer "+node.Token)
	}
	if proto := r.Header.Get("Sec-WebSocket-Protocol"); proto != "" {
		dialHeader.Set("Sec-WebSocket-Protocol", proto)
	}
	if al := strings.TrimSpace(r.Header.Get("Accept-Language")); al != "" {
		dialHeader.Set("Accept-Language", al)
	}

	dialer := websocket.Dialer{
		Proxy:             nil,
		NetDialContext:    h.dialTunnelOrDirect(&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}),
		HandshakeTimeout:  5 * time.Second,
		ReadBufferSize:    65536,
		WriteBufferSize:   65536,
		EnableCompression: false,
	}

	upstreamConn, resp, err := dialer.DialContext(r.Context(), upstreamURL, dialHeader)
	if err != nil {
		if resp != nil {
			var respBody []byte
			if resp.Body != nil {
				respBody, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				_ = resp.Body.Close()
			}
			if resp.StatusCode != 0 && resp.StatusCode != http.StatusSwitchingProtocols {
				copyResponseHeaders(w.Header(), resp.Header, true)
				w.Header().Set("Content-Length", strconv.Itoa(len(respBody)))
				w.WriteHeader(resp.StatusCode)
				if len(respBody) > 0 {
					_, _ = w.Write(respBody)
				}
				return
			}
		}
		h.markNodeError(node.ID, err)
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("node %s websocket dial failed: %v", node.Name, err))
		return
	}

	var upgradeRespHdr http.Header
	if resp != nil {
		if negotiatedProto := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Protocol")); negotiatedProto != "" {
			upgradeRespHdr = http.Header{"Sec-WebSocket-Protocol": []string{negotiatedProto}}
		}
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}

	clientConn, err := hubWSUpgrader.Upgrade(w, r, upgradeRespHdr)
	if err != nil {
		_ = upstreamConn.Close()
		slog.Warn("[HubRPCMux] Client upgrade failed", "node", node.ID, "err", err)
		return
	}
	_ = clientConn.SetCompressionLevel(flate.BestSpeed)

	untrackClient := h.trackWS(clientConn)
	untrackUpstream := h.trackWS(upstreamConn)
	defer untrackClient()
	defer untrackUpstream()

	clientConn.SetReadLimit(hubWSMaxMessageBytes)
	upstreamConn.SetReadLimit(hubWSMaxMessageBytes)
	_ = clientConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
	_ = upstreamConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
	clientConn.SetPongHandler(func(string) error {
		return clientConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
	})
	upstreamConn.SetPongHandler(func(string) error {
		return upstreamConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
	})

	var clientWriteMu, upstreamWriteMu sync.Mutex
	stopPing := make(chan struct{})
	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			close(stopPing)
			_ = clientConn.Close()
			_ = upstreamConn.Close()
		})
	}
	defer closeBoth()

	go func() {
		ticker := time.NewTicker(hubWSPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopPing:
				return
			case <-ticker.C:
				clientWriteMu.Lock()
				_ = clientConn.SetWriteDeadline(time.Now().Add(hubWSWriteTimeout))
				err1 := clientConn.WriteMessage(websocket.PingMessage, nil)
				clientWriteMu.Unlock()

				upstreamWriteMu.Lock()
				_ = upstreamConn.SetWriteDeadline(time.Now().Add(hubWSWriteTimeout))
				err2 := upstreamConn.WriteMessage(websocket.PingMessage, nil)
				upstreamWriteMu.Unlock()

				if err1 != nil || err2 != nil {
					closeBoth()
					return
				}
			}
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	upstreamDone := make(chan struct{})

	// client -> upstream (with muxOpen policy inspection)
	go func() {
		defer wg.Done()
		defer closeBoth()
		for {
			mt, msg, err := clientConn.ReadMessage()
			if err != nil {
				if forwardWSClose(upstreamConn, err) {
					select {
					case <-upstreamDone:
					case <-time.After(150 * time.Millisecond):
					}
				}
				return
			}
			_ = clientConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))

			if len(msg) >= 5 && msg[0] == hubMuxOpOpen {
				streamID := binary.BigEndian.Uint32(msg[1:5])
				if errMsg := h.authorizeRPCMuxOpen(r.Context(), node, msg[5:]); errMsg != "" {
					_ = clientConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
					if wErr := writeHubRPCMuxError(clientConn, &clientWriteMu, streamID, errMsg); wErr != nil {
						return
					}
					continue
				}
				_ = clientConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
			}

			upstreamWriteMu.Lock()
			_ = upstreamConn.SetWriteDeadline(time.Now().Add(hubWSWriteTimeout))
			wErr := upstreamConn.WriteMessage(mt, msg)
			upstreamWriteMu.Unlock()
			if wErr != nil {
				return
			}
		}
	}()

	// upstream -> client
	go func() {
		defer close(upstreamDone)
		defer wg.Done()
		defer closeBoth()
		for {
			mt, msg, err := upstreamConn.ReadMessage()
			if err != nil {
				forwardWSClose(clientConn, err)
				return
			}
			_ = upstreamConn.SetReadDeadline(time.Now().Add(hubWSReadTimeout))
			clientWriteMu.Lock()
			_ = clientConn.SetWriteDeadline(time.Now().Add(hubWSWriteTimeout))
			wErr := clientConn.WriteMessage(mt, msg)
			clientWriteMu.Unlock()
			if wErr != nil {
				return
			}
		}
	}()

	wg.Wait()
}
