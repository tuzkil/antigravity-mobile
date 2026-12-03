package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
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
	"time"

	"antigravity-mobile/internal/proxy"
)

const (
	nodeProjectIDPrefix = "mgy-node:"
	nodeURIQueryParam   = "mgy_node"
)

var brainCascadeRe = regexp.MustCompile(`(?i)(?:/brain/|/static/artifacts/)([A-Za-z0-9][A-Za-z0-9._-]{2,127})(?:/|$)`)

// EncodeNodeProjectID wraps a remote node's project ID so colliding IDs across nodes stay unique
// and carry lossless routing metadata.
func EncodeNodeProjectID(nodeID, origID string) string {
	nodeID = strings.TrimSpace(nodeID)
	origID = strings.TrimSpace(origID)
	if nodeID == "" || nodeID == LocalNodeID {
		return origID
	}
	return nodeProjectIDPrefix + nodeID + ":" + origID
}

// DecodeNodeProjectID extracts (nodeID, origID, ok) from an encoded Hub project ID.
func DecodeNodeProjectID(raw string) (string, string, bool) {
	if !strings.HasPrefix(raw, nodeProjectIDPrefix) {
		return "", raw, false
	}
	rest := strings.TrimPrefix(raw, nodeProjectIDPrefix)
	idx := strings.Index(rest, ":")
	if idx <= 0 {
		return "", raw, false
	}
	return rest[:idx], rest[idx+1:], true
}

// AppendNodeHintToURI attaches ?mgy_node=<nodeID> onto a workspace/file URI without mutating its path.
func AppendNodeHintToURI(rawURI, nodeID string) string {
	rawURI = strings.TrimSpace(rawURI)
	nodeID = strings.TrimSpace(nodeID)
	if rawURI == "" || nodeID == "" || nodeID == LocalNodeID {
		return rawURI
	}
	u, err := url.Parse(rawURI)
	if err != nil {
		return rawURI
	}
	q := u.Query()
	q.Set(nodeURIQueryParam, nodeID)
	u.RawQuery = q.Encode()
	return u.String()
}

// StripNodeHintFromURI extracts and strips ?mgy_node=<nodeID> from a URI.
func StripNodeHintFromURI(rawURI string) (cleanURI string, nodeID string, found bool) {
	rawURI = strings.TrimSpace(rawURI)
	if rawURI == "" || !strings.Contains(rawURI, nodeURIQueryParam) {
		return rawURI, "", false
	}
	u, err := url.Parse(rawURI)
	if err != nil {
		return rawURI, "", false
	}
	q := u.Query()
	nid := strings.TrimSpace(q.Get(nodeURIQueryParam))
	if nid == "" {
		return rawURI, "", false
	}
	q.Del(nodeURIQueryParam)
	u.RawQuery = q.Encode()
	return u.String(), nid, true
}

func normalizeWorkspaceKey(raw string) string {
	s, _, _ := StripNodeHintFromURI(raw)
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(s), "file://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			s = u.Path
		}
	}
	s = strings.ReplaceAll(s, "\\", "/")
	s = strings.TrimRight(s, "/")
	return s
}

// =========================================================================
// Phase 2A: Cross-Node Projects & New Conversation Creation
// =========================================================================

func (h *Hub) handleAggregatedProjects(w http.ResponseWriter, r *http.Request, local http.Handler) {
	multiNode := h.isMultiNode()
	remoteNodes := h.filteredRemoteNodes()
	includeLocal := h.includeLocalInAggregation()

	type projResult struct {
		nodeID   string
		nodeName string
		items    []proxy.ProjectItem
	}
	var results []projResult
	var mu sync.Mutex
	var wg sync.WaitGroup

	if includeLocal {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			local.ServeHTTP(rec, cloneLocalRequest(r, nil))
			if rec.Code != http.StatusOK {
				return
			}
			var items []proxy.ProjectItem
			if json.Unmarshal(rec.Body.Bytes(), &items) == nil {
				mu.Lock()
				results = append(results, projResult{
					nodeID:   LocalNodeID,
					nodeName: h.localNodeDisplayName(),
					items:    items,
				})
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
			code, _, body, err := h.doNodeRequest(ctx, h.listClient, node, http.MethodGet, "/gateway/projects", "", nil, "")
			if err != nil || code != http.StatusOK {
				return
			}
			var items []proxy.ProjectItem
			if json.Unmarshal(body, &items) == nil {
				h.ext.recordProjects(node.ID, node.Name, items)
				mu.Lock()
				results = append(results, projResult{
					nodeID:   node.ID,
					nodeName: node.Name,
					items:    items,
				})
				mu.Unlock()
			}
		}(n)
	}
	wg.Wait()

	seenProjNodes := make(map[string]bool, len(results))
	for _, res := range results {
		seenProjNodes[res.nodeID] = true
	}
	var offlineProj []projResult
	for _, n := range remoteNodes {
		if seenProjNodes[n.ID] {
			continue
		}
		if offName, cached, ok := h.ext.offlineProjects(n.ID); ok {
			if offName == "" {
				offName = n.Name
			}
			for i := range cached {
				cached[i].Name = prefixOfflineNode(offName, cached[i].Name)
				if cached[i].Alias != "" {
					cached[i].Alias = prefixOfflineNode(offName, cached[i].Alias)
				}
			}
			offlineProj = append(offlineProj, projResult{
				nodeID:   n.ID,
				nodeName: offName,
				items:    cached,
			})
		}
	}
	results = append(results, offlineProj...)

	nodeByID := make(map[string]NodeConfig, len(remoteNodes))
	for _, n := range remoteNodes {
		nodeByID[n.ID] = n
	}

	merged := make([]proxy.ProjectItem, 0, 32)
	for _, res := range results {
		var nodeCfg NodeConfig
		hasNodeCfg := false
		if res.nodeID != LocalNodeID {
			nodeCfg, hasNodeCfg = nodeByID[res.nodeID]
		}
		for _, item := range res.items {
			if hasNodeCfg && len(nodeCfg.DenyPaths) > 0 {
				if h.checkNodePolicy(nodeCfg, false, item.URI, item.Path) != nil {
					continue
				}
			}
			if item.URI != "" {
				h.indexWorkspace(item.URI, res.nodeID)
			} else if item.Path != "" {
				h.indexWorkspace(item.Path, res.nodeID)
			}
			if item.ID != "" {
				h.indexProjectID(item.ID, res.nodeID)
			}

			if multiNode {
				prefix := "[" + res.nodeName + "] "
				offlinePrefix := "[" + res.nodeName + "·离线] "
				if !strings.HasPrefix(item.Name, prefix) && !strings.HasPrefix(item.Name, offlinePrefix) {
					item.Name = prefix + item.Name
				}
				if item.Alias != "" && !strings.HasPrefix(item.Alias, prefix) && !strings.HasPrefix(item.Alias, offlinePrefix) {
					item.Alias = prefix + item.Alias
				}
			}
			if res.nodeID != LocalNodeID {
				item.URI = AppendNodeHintToURI(item.URI, res.nodeID)
				item.ID = EncodeNodeProjectID(res.nodeID, item.ID)
				if multiNode && item.Path != "" {
					item.Path = EncodeNodePath(res.nodeID, item.Path)
				}
			}
			merged = append(merged, item)
		}
	}

	sortProjectsSlice(merged)

	writeJSON(w, http.StatusOK, merged)
}

func (h *Hub) handleAggregatedReadProjects(w http.ResponseWriter, r *http.Request, local http.Handler) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 256*1024))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	if len(bytes.TrimSpace(bodyBytes)) == 0 {
		bodyBytes = []byte("{}")
	}

	remoteNodes := h.filteredRemoteNodes()
	includeLocal := h.includeLocalInAggregation()
	multiNode := h.isMultiNode()

	nodeByID := make(map[string]NodeConfig, len(remoteNodes))
	for _, n := range remoteNodes {
		nodeByID[n.ID] = n
	}

	var allProjects []map[string]any
	var mu sync.Mutex
	var wg sync.WaitGroup

	appendRaw := func(nodeID, nodeName string, raw []byte) {
		var env struct {
			Projects []map[string]any `json:"projects"`
		}
		if json.Unmarshal(raw, &env) != nil || len(env.Projects) == 0 {
			return
		}
		nodeCfg, hasNodeCfg := nodeByID[nodeID]
		mu.Lock()
		defer mu.Unlock()
		for _, prj := range env.Projects {
			if prj == nil {
				continue
			}
			if nodeID != LocalNodeID && hasNodeCfg && len(nodeCfg.DenyPaths) > 0 {
				var candPaths []string
				if uris, ok := prj["workspaceUris"].([]any); ok {
					for _, u := range uris {
						if us, _ := u.(string); us != "" {
							candPaths = append(candPaths, us)
						}
					}
				}
				if pStr, _ := prj["path"].(string); pStr != "" {
					candPaths = append(candPaths, pStr)
				}
				if uStr, _ := prj["uri"].(string); uStr != "" {
					candPaths = append(candPaths, uStr)
				}
				if len(candPaths) > 0 && h.checkNodePolicy(nodeCfg, false, candPaths...) != nil {
					continue
				}
			}
			if pid, _ := prj["projectId"].(string); pid != "" {
				h.indexProjectID(pid, nodeID)
				if nodeID != LocalNodeID {
					prj["projectId"] = EncodeNodeProjectID(nodeID, pid)
				}
			}
			if uris, ok := prj["workspaceUris"].([]any); ok {
				for idx, u := range uris {
					if us, _ := u.(string); us != "" {
						h.indexWorkspace(us, nodeID)
						if nodeID != LocalNodeID {
							uris[idx] = AppendNodeHintToURI(us, nodeID)
						}
					}
				}
			}
			if multiNode {
				if name, _ := prj["name"].(string); name != "" {
					prefix := "[" + nodeName + "] "
					if !strings.HasPrefix(name, prefix) {
						prj["name"] = prefix + name
					}
				}
			}
			allProjects = append(allProjects, prj)
		}
	}

	if includeLocal {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			local.ServeHTTP(rec, cloneLocalRequest(r, bodyBytes))
			if rec.Code == http.StatusOK {
				appendRaw(LocalNodeID, h.localNodeDisplayName(), rec.Body.Bytes())
			}
		}()
	}

	for _, n := range remoteNodes {
		wg.Add(1)
		go func(node NodeConfig) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), h.listTimeout)
			defer cancel()
			code, _, respBody, reqErr := h.doNodeRequest(
				ctx, h.listClient, node, http.MethodPost,
				"/api/exa.language_server_pb.LanguageServerService/ReadProjects",
				"", bodyBytes, "application/json",
			)
			if reqErr == nil && code == http.StatusOK {
				appendRaw(node.ID, node.Name, respBody)
			}
		}(n)
	}
	wg.Wait()

	if allProjects == nil {
		allProjects = []map[string]any{}
	}
	respBytes, _ := json.Marshal(map[string]any{"projects": allProjects})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connect-Protocol-Version", "1")
	w.Header().Set("Content-Length", strconv.Itoa(len(respBytes)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBytes)
}

// handleWorkspaceOrCreationRoute handles StartCascade, /gateway/cascade/new, /gateway/worktree/*,
// /gateway/git/*, /gateway/projects/alias|trust, and /gateway/search/code|files.
// It resolves the target node from encoded projectId / ?mgy_node= URI hints / cascadeId / workspaceIndex,
// strips Hub-internal markers before forwarding, and indexes newly created cascadeIds immediately.
func (h *Hub) handleWorkspaceOrCreationRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	var bodyBytes []byte
	var rawMap map[string]any
	if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, 5<<20))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to read request body")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		r.ContentLength = int64(len(bodyBytes))
		if len(bodyBytes) > 0 {
			_ = json.Unmarshal(bodyBytes, &rawMap)
		}
	}

	targetNodeID := ""
	workspaceImplicitNodeID := ""
	cascadeImplicitNodeID := ""
	explicitTarget := false
	modifiedBody := false

	// 1. Explicit query parameter (?node= / ?mgy_node=)
	if explicit := firstNonEmpty(r.URL.Query().Get("node"), r.URL.Query().Get(nodeURIQueryParam)); explicit != "" {
		targetNodeID = explicit
		explicitTarget = true
	}

	// 1b. Explicit JSON body nodeId (must precede implicit query/body index lookups)
	if rawMap != nil {
		if explicit := stringField(rawMap, "nodeId"); explicit != "" {
			if targetNodeID == "" {
				targetNodeID = explicit
				explicitTarget = true
			}
			delete(rawMap, "nodeId")
			modifiedBody = true
		}
	}

	// 2. Query parameters cascadeId / projectId / workspace / uri
	q := r.URL.Query()
	queryModified := false
	if pid := strings.TrimSpace(q.Get("projectId")); pid != "" {
		if nid, orig, ok := DecodeNodeProjectID(pid); ok {
			if targetNodeID == "" {
				targetNodeID = nid
				explicitTarget = true
			}
			q.Set("projectId", orig)
			queryModified = true
		} else if workspaceImplicitNodeID == "" {
			if nid, ok := h.lookupProjectIDNode(pid); ok {
				workspaceImplicitNodeID = nid
			}
		}
	}
	var candidatePaths []string
	for _, key := range []string{"workspaceUri", "workspace", "uri", "repoUri", "repoPath", "repoRoot", "worktreeDirUri", "targetWorkspaceUri", "workspacePath", "targetDir", "parentDir", "parentDirUri", "path"} {
		if rawVal := strings.TrimSpace(q.Get(key)); rawVal != "" {
			hadHint := false
			if nid, clean, ok := h.decodeNodePathForRequest(rawVal, targetNodeID != ""); ok {
				if targetNodeID == "" {
					targetNodeID = nid
					explicitTarget = true
				}
				q.Set(key, clean)
				queryModified = true
				rawVal = clean
				hadHint = true
			}
			if clean, nid, ok := StripNodeHintFromURI(rawVal); ok {
				if targetNodeID == "" {
					targetNodeID = nid
					explicitTarget = true
				}
				q.Set(key, clean)
				queryModified = true
				rawVal = clean
				hadHint = true
			}
			if !hadHint && workspaceImplicitNodeID == "" {
				if nid, ok := h.lookupUniqueWorkspaceNode(rawVal); ok {
					workspaceImplicitNodeID = nid
				}
			}
			candidatePaths = append(candidatePaths, rawVal)
		}
	}
	qCascadeID := extractCascadeIDFromQuery(q)
	if qCascadeID != "" {
		if nid, ok := h.lookupCascadeNode(qCascadeID); ok {
			cascadeImplicitNodeID = nid
		}
	}

	// 3. JSON body fields (encoded projectId, URI hints, path tags, cascadeId, workspaceIndex)
	bodyCascadeID := ""
	if rawMap != nil {
		if pid, _ := rawMap["projectId"].(string); pid != "" {
			if nid, orig, ok := DecodeNodeProjectID(pid); ok {
				if targetNodeID == "" {
					targetNodeID = nid
					explicitTarget = true
				}
				rawMap["projectId"] = orig
				modifiedBody = true
			} else if workspaceImplicitNodeID == "" {
				if nid, ok := h.lookupProjectIDNode(pid); ok {
					workspaceImplicitNodeID = nid
				}
			}
		}
		for _, field := range []string{"workspaceUri", "repoUri", "repoPath", "repoRoot", "worktreeDirUri", "targetWorkspaceUri", "workspacePath", "targetDir", "parentDir", "parentDirUri", "path"} {
			if rawVal, ok := rawMap[field].(string); ok && strings.TrimSpace(rawVal) != "" {
				hadHint := false
				if nid, clean, ok := h.decodeNodePathForRequest(rawVal, targetNodeID != ""); ok {
					if targetNodeID == "" {
						targetNodeID = nid
						explicitTarget = true
					}
					rawMap[field] = clean
					modifiedBody = true
					rawVal = clean
					hadHint = true
				}
				if clean, nid, ok := StripNodeHintFromURI(rawVal); ok {
					if targetNodeID == "" {
						targetNodeID = nid
						explicitTarget = true
					}
					rawMap[field] = clean
					modifiedBody = true
					rawVal = clean
					hadHint = true
				}
				if !hadHint && workspaceImplicitNodeID == "" {
					if nid, ok := h.lookupUniqueWorkspaceNode(rawVal); ok {
						workspaceImplicitNodeID = nid
					}
				}
				candidatePaths = append(candidatePaths, rawVal)
			}
		}
		for _, arrField := range []string{"workspaceUris", "paths"} {
			if uris, ok := rawMap[arrField].([]any); ok {
				for i, u := range uris {
					if us, ok := u.(string); ok && strings.TrimSpace(us) != "" {
						hadHint := false
						if nid, clean, ok := h.decodeNodePathForRequest(us, targetNodeID != ""); ok {
							if targetNodeID == "" {
								targetNodeID = nid
								explicitTarget = true
							}
							uris[i] = clean
							modifiedBody = true
							us = clean
							hadHint = true
						}
						if clean, nid, ok := StripNodeHintFromURI(us); ok {
							if targetNodeID == "" {
								targetNodeID = nid
								explicitTarget = true
							}
							uris[i] = clean
							modifiedBody = true
							us = clean
							hadHint = true
						}
						if !hadHint && arrField == "workspaceUris" && workspaceImplicitNodeID == "" {
							if nid, ok := h.lookupUniqueWorkspaceNode(us); ok {
								workspaceImplicitNodeID = nid
							}
						}
						candidatePaths = append(candidatePaths, us)
					}
				}
			}
		}
		if r.URL.Path == "/gateway/git/discard" {
			if normRepo := normalizePolicyPath(stringField(rawMap, "repoPath")); normRepo != "" {
				if sub := stringField(rawMap, "path"); sub != "" && !strings.HasPrefix(sub, "/") && !strings.HasPrefix(strings.ToLower(sub), "file://") {
					candidatePaths = append(candidatePaths, path.Join(normRepo, strings.ReplaceAll(sub, "\\", "/")))
				}
				if subList, ok := rawMap["paths"].([]any); ok {
					for _, s := range subList {
						if sub, ok := s.(string); ok {
							sub = strings.TrimSpace(sub)
							if sub != "" && !strings.HasPrefix(sub, "/") && !strings.HasPrefix(strings.ToLower(sub), "file://") {
								candidatePaths = append(candidatePaths, path.Join(normRepo, strings.ReplaceAll(sub, "\\", "/")))
							}
						}
					}
				}
			}
		}
		bodyCascadeID = extractCascadeIDFromMap(rawMap)
		if qCascadeID == "" && bodyCascadeID != "" {
			if nid, ok := h.lookupCascadeNode(bodyCascadeID); ok {
				cascadeImplicitNodeID = nid
			}
		}
	}

	isCreation := r.URL.Path == "/gateway/cascade/new" ||
		isRPCMethod(r.URL.Path, "StartCascade") ||
		r.URL.Path == "/gateway/worktree/create"
	isWrite := r.Method != http.MethodGet && !isReadOnlyHubRPC(r.URL.Path)
	isCascadeScopedWorkspaceRoute := !isCreation && (r.URL.Path == "/gateway/worktree/pr" ||
		strings.HasPrefix(r.URL.Path, "/gateway/git/") ||
		strings.HasPrefix(r.URL.Path, "/gateway/worktree/") ||
		r.URL.Path == "/gateway/search/code" ||
		r.URL.Path == "/gateway/search/files")
	needsCascadeWorkspacePolicy := h.ext != nil && isCascadeScopedWorkspaceRoute
	hasExplicitCascadeID := qCascadeID != "" || bodyCascadeID != ""

	if !explicitTarget {
		if cascadeImplicitNodeID != "" {
			targetNodeID = cascadeImplicitNodeID
		} else if !(hasExplicitCascadeID && isCascadeScopedWorkspaceRoute) {
			targetNodeID = workspaceImplicitNodeID
		}
	}

	if modifiedBody && rawMap != nil {
		if patched, err := json.Marshal(rawMap); err == nil {
			bodyBytes = patched
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			r.ContentLength = int64(len(bodyBytes))
		}
	}

	var overrideQuery *string
	if queryModified || q.Has("node") || q.Has(nodeURIQueryParam) {
		q.Del("node")
		q.Del(nodeURIQueryParam)
		enc := q.Encode()
		overrideQuery = &enc
		r.URL.RawQuery = enc
	}

	if needsCascadeWorkspacePolicy {
		var missingCID string
		targetNodeID, candidatePaths, missingCID = h.ext.prepareWorktreePRRouting(r.Context(), local, targetNodeID, q, rawMap, candidatePaths)
		if missingCID != "" {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("cascade not found: %s", missingCID))
			return
		}
	}
	remoteNode, useRemote, status, pErr := h.resolveNodeSelection(targetNodeID, explicitTarget, isWrite, candidatePaths...)
	if pErr != nil {
		writeJSONError(w, status, pErr.Error())
		return
	}
	if useRemote && needsCascadeWorkspacePolicy {
		if err := h.ext.checkWorktreePRRemotePolicy(r.Context(), remoteNode, isWrite, q, rawMap, candidatePaths); err != nil {
			writeJSONError(w, http.StatusForbidden, err.Error())
			return
		}
	}

	if !useRemote {
		if isCreation {
			rec := httptest.NewRecorder()
			local.ServeHTTP(rec, cloneLocalRequest(r, bodyBytes))
			if rec.Code >= 200 && rec.Code < 300 {
				if cid := extractNewCascadeIDFromResponse(rec.Body.Bytes()); cid != "" {
					h.indexCascade(cid, LocalNodeID)
					if len(candidatePaths) > 0 && h.ext != nil {
						h.ext.indexCascadeWorkspaces(cid, candidatePaths...)
					}
				}
				h.BumpEvents()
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

	var inspect func(statusCode int, respBody []byte)
	if isCreation {
		inspect = func(statusCode int, respBody []byte) {
			if statusCode >= 200 && statusCode < 300 {
				if cid := extractNewCascadeIDFromResponse(respBody); cid != "" {
					h.indexCascade(cid, remoteNode.ID)
					if len(candidatePaths) > 0 && h.ext != nil {
						h.ext.indexCascadeWorkspaces(cid, candidatePaths...)
					}
				}
				h.BumpEvents()
			}
		}
	}
	if (r.URL.Path == "/gateway/search/code" || r.URL.Path == "/gateway/search/files") && len(remoteNode.DenyPaths) > 0 {
		h.forwardWorkspaceSearchWithDenyFilter(w, r, remoteNode, overrideQuery, bodyBytes)
		return
	}
	h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, bodyBytes, inspect)
}

// =========================================================================
// Phase 2B: Cross-Node Attachment Upload & Lazy Replication
// =========================================================================

func (h *Hub) handleHubAttachmentUpload(w http.ResponseWriter, r *http.Request, local http.Handler) {
	// If the caller explicitly hints a node or cascadeId, validate fail-closed and enforce ReadOnly/DenyPaths.
	targetNodeID := firstNonEmpty(r.URL.Query().Get("node"), r.URL.Query().Get(nodeURIQueryParam))
	overrideQuery := stripNodeQueryParams(r)
	cid := extractCascadeIDFromQuery(r.URL.Query())
	candidatePaths := extractCascadeCandidatePaths(r.URL.Query(), nil)
	if h.ext != nil && cid != "" {
		if cached := h.ext.lookupCascadeWorkspaces(cid); len(cached) > 0 {
			candidatePaths = append(candidatePaths, cached...)
		}
	}

	forwardAttachment := func(node NodeConfig) {
		if h.isTunnelNode(node) && (h.tunnels == nil || !h.tunnels.IsConnected(node.ID)) {
			writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("node %s reverse tunnel disconnected", node.Name))
			return
		}
		if h.ext != nil {
			if err := h.ext.checkWorktreePRRemotePolicy(r.Context(), node, true, r.URL.Query(), nil, candidatePaths); err != nil {
				writeJSONError(w, http.StatusForbidden, err.Error())
				return
			}
		}
		h.forwardHTTPToNode(w, r, node, "", overrideQuery, nil, func(statusCode int, respBody []byte) {
			if statusCode >= 200 && statusCode < 300 {
				var att proxy.Attachment
				if json.Unmarshal(respBody, &att) == nil && att.ID != "" {
					h.indexMu.Lock()
					entry := h.attachments[att.ID]
					if entry == nil {
						entry = &localAttachmentEntry{replicated: make(map[string]proxy.Attachment)}
						h.attachments[att.ID] = entry
					}
					entry.replicated[node.ID] = att
					h.indexMu.Unlock()
				}
			}
		})
	}

	if targetNodeID != "" {
		remoteNode, useRemote, status, pErr := h.resolveExplicitTargetNode(targetNodeID, true, false, candidatePaths...)
		if pErr != nil {
			writeJSONError(w, status, pErr.Error())
			return
		}
		if useRemote {
			forwardAttachment(remoteNode)
			return
		}
	} else if cid != "" {
		resolvedNodeID, found := h.lookupCascadeNode(cid)
		if !found && len(h.filteredRemoteNodes()) > 0 {
			h.refreshCascadeIndexQuick(r.Context())
			resolvedNodeID, found = h.lookupCascadeNode(cid)
			if !found {
				resolvedNodeID, found = h.probeHiddenCascadeNode(r.Context(), cid)
			}
		}
		if !found && !h.opts.Headless && local != nil {
			if h.probeLocalCascade(r.Context(), local, cid) {
				resolvedNodeID = LocalNodeID
				found = true
				h.indexCascade(cid, LocalNodeID)
			}
		}
		if !found {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("cascade not found: %s", cid))
			return
		}
		if resolvedNodeID == LocalNodeID {
			if h.opts.Headless {
				writeJSONError(w, http.StatusNotFound, "local node unavailable in headless hub mode")
				return
			}
		} else {
			remoteNode, _, status, pErr := h.resolveExplicitTargetNode(resolvedNodeID, true, false, candidatePaths...)
			if pErr != nil {
				writeJSONError(w, status, pErr.Error())
				return
			}
			forwardAttachment(remoteNode)
			return
		}
	}

	// Default path: stage attachment in Hub's local inbox (works even in headless mode without local LS!)
	// and index its local path so SendUserCascadeMessage can lazily replicate it to whichever remote node
	// ultimately owns the target conversation.
	rec := httptest.NewRecorder()
	local.ServeHTTP(rec, cloneLocalRequest(r, nil))
	respBytes := rec.Body.Bytes()
	if rec.Code >= 200 && rec.Code < 300 {
		var att proxy.Attachment
		if json.Unmarshal(respBytes, &att) == nil && att.ID != "" {
			h.indexMu.Lock()
			entry := h.attachments[att.ID]
			if entry == nil {
				entry = &localAttachmentEntry{replicated: make(map[string]proxy.Attachment)}
				h.attachments[att.ID] = entry
			}
			entry.local = att
			h.indexMu.Unlock()
		}
	}
	copyResponseHeaders(w.Header(), rec.Header(), true)
	w.Header().Set("Content-Length", strconv.Itoa(len(respBytes)))
	w.WriteHeader(rec.Code)
	_, _ = w.Write(respBytes)
}

// replicateAttachmentsForRemoteNode ensures any attachment IDs referenced by a SendUserCascadeMessage
// (or /gateway/btw/start) payload exist on the target remote node, uploading missing files from Hub's
// local inbox and rewriting any embedded Hub disk paths to the remote node's disk paths.
func (h *Hub) replicateAttachmentsForRemoteNode(ctx context.Context, node NodeConfig, rawMap map[string]any) ([]byte, bool, error) {
	ids := collectAttachmentIDsFromMessageMap(rawMap)
	if len(ids) == 0 {
		return nil, false, nil
	}

	pathReplacements := make(map[string]string)
	for _, id := range ids {
		localAtt, remoteAtt, alreadyOnNode := h.lookupAttachmentState(id, node.ID)
		if alreadyOnNode {
			if localAtt.Path != "" && remoteAtt.Path != "" && localAtt.Path != remoteAtt.Path {
				pathReplacements[localAtt.Path] = remoteAtt.Path
			}
			continue
		}

		// Locate attachment file on Hub disk (from memory index or inbox scan).
		if localAtt.Path == "" {
			if found, ok := proxy.FindAttachmentByID(id); ok {
				localAtt = found
			} else {
				// Attachment may have been uploaded directly to the remote node previously; let remote resolve it.
				continue
			}
		}

		uploaded, err := h.uploadFileToRemoteNode(ctx, node, localAtt)
		if err != nil {
			return nil, false, err
		}
		h.recordReplicatedAttachment(id, localAtt, node.ID, uploaded)
		if localAtt.Path != "" && uploaded.Path != "" && localAtt.Path != uploaded.Path {
			pathReplacements[localAtt.Path] = uploaded.Path
		}
	}

	if len(pathReplacements) == 0 {
		return nil, false, nil
	}

	rewriteStrings := func(s string) (string, bool) {
		orig := s
		for oldPath, newPath := range pathReplacements {
			if strings.Contains(s, oldPath) {
				s = strings.ReplaceAll(s, oldPath, newPath)
			}
		}
		return s, s != orig
	}

	changed := false
	if t, ok := rawMap["text"].(string); ok {
		if nt, mod := rewriteStrings(t); mod {
			rawMap["text"] = nt
			changed = true
		}
	}
	if items, ok := rawMap["items"].([]any); ok {
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					if nt, mod := rewriteStrings(t); mod {
						m["text"] = nt
						changed = true
					}
				}
			}
		}
	}
	if !changed {
		return nil, false, nil
	}
	out, err := json.Marshal(rawMap)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func collectAttachmentIDsFromMessageMap(rawMap map[string]any) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}

	if raw, ok := rawMap["attachments"].([]any); ok {
		for _, item := range raw {
			switch v := item.(type) {
			case string:
				add(v)
			case map[string]any:
				if id, ok := v["id"].(string); ok {
					add(id)
				}
			}
		}
	}
	if t, ok := rawMap["text"].(string); ok {
		for _, id := range proxy.ExtractAttachmentIDsFromText(t) {
			add(id)
		}
	}
	if items, ok := rawMap["items"].([]any); ok {
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					for _, id := range proxy.ExtractAttachmentIDsFromText(t) {
						add(id)
					}
				}
			}
		}
	}
	return out
}

func (h *Hub) lookupAttachmentState(id, nodeID string) (localAtt proxy.Attachment, remoteAtt proxy.Attachment, alreadyOnNode bool) {
	h.indexMu.RLock()
	defer h.indexMu.RUnlock()
	entry := h.attachments[id]
	if entry == nil {
		return proxy.Attachment{}, proxy.Attachment{}, false
	}
	localAtt = entry.local
	if r, ok := entry.replicated[nodeID]; ok {
		return localAtt, r, true
	}
	return localAtt, proxy.Attachment{}, false
}

func (h *Hub) recordReplicatedAttachment(id string, localAtt proxy.Attachment, nodeID string, remoteAtt proxy.Attachment) {
	h.indexMu.Lock()
	defer h.indexMu.Unlock()
	entry := h.attachments[id]
	if entry == nil {
		entry = &localAttachmentEntry{replicated: make(map[string]proxy.Attachment)}
		h.attachments[id] = entry
	}
	if localAtt.Path != "" {
		entry.local = localAtt
	}
	entry.replicated[nodeID] = remoteAtt
}

func (h *Hub) uploadFileToRemoteNode(ctx context.Context, node NodeConfig, localAtt proxy.Attachment) (proxy.Attachment, error) {
	f, err := os.Open(localAtt.Path)
	if err != nil {
		return proxy.Attachment{}, fmt.Errorf("open hub attachment %s: %w", localAtt.ID, err)
	}
	defer f.Close()

	name := localAtt.Name
	if name == "" {
		name = filepath.Base(localAtt.Path)
	}
	targetURL, err := buildNodeURL(node.BaseURL, "/api/v1/attachments", "")
	if err != nil {
		return proxy.Attachment{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, f)
	if err != nil {
		return proxy.Attachment{}, err
	}
	h.applyNodeHeaders(req.Header, nil, node)
	req.Header.Set("X-File-Name", url.PathEscape(name))
	if localAtt.Mime != "" {
		req.Header.Set("Content-Type", localAtt.Mime)
	} else {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	if st, err := f.Stat(); err == nil {
		req.ContentLength = st.Size()
	}

	resp, err := h.streamClient.Do(req)
	if err != nil {
		return proxy.Attachment{}, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return proxy.Attachment{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return proxy.Attachment{}, fmt.Errorf("remote attachment upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var uploaded proxy.Attachment
	if err := json.Unmarshal(respBody, &uploaded); err != nil {
		return proxy.Attachment{}, fmt.Errorf("decode remote attachment response: %w", err)
	}
	return uploaded, nil
}

// =========================================================================
// Phase 2C: Cross-Node File & Artifact Reading
// =========================================================================

func (h *Hub) handleCrossNodeFile(w http.ResponseWriter, r *http.Request, local http.Handler) {
	q := r.URL.Query()
	queryModified := false

	explicitNodeID := firstNonEmpty(q.Get("node"), q.Get(nodeURIQueryParam))
	if explicitNodeID != "" || q.Has("node") || q.Has(nodeURIQueryParam) {
		q.Del("node")
		q.Del(nodeURIQueryParam)
		queryModified = true
	}

	uriHintNodeID := ""
	rawURI := strings.TrimSpace(q.Get("uri"))
	if rawURI != "" {
		if nid, clean, ok := h.decodeNodePathForRequest(rawURI, explicitNodeID != ""); ok {
			uriHintNodeID = nid
			rawURI = clean
			q.Set("uri", clean)
			queryModified = true
		}
		if clean, nid, ok := StripNodeHintFromURI(rawURI); ok {
			if uriHintNodeID == "" {
				uriHintNodeID = nid
			}
			rawURI = clean
			q.Set("uri", clean)
			queryModified = true
			if nid2, clean2, ok2 := h.decodeNodePathForRequest(rawURI, explicitNodeID != "" || uriHintNodeID != ""); ok2 {
				if uriHintNodeID == "" {
					uriHintNodeID = nid2
				}
				rawURI = clean2
				q.Set("uri", clean2)
			}
		}
	}

	fileCascadeID := extractCascadeIDFromQuery(q)
	if fileCascadeID == "" {
		for _, candidate := range []string{rawURI, r.URL.Path} {
			if m := brainCascadeRe.FindStringSubmatch(candidate); len(m) >= 2 {
				fileCascadeID = m[1]
				break
			}
		}
	}

	var candidatePaths []string
	if rawURI != "" {
		candidatePaths = append(candidatePaths, rawURI)
		if strings.Contains(rawURI, "%") {
			if unesc, err := url.PathUnescape(rawURI); err == nil && unesc != "" && unesc != rawURI {
				candidatePaths = append(candidatePaths, unesc)
			}
		}
	}
	if strings.HasPrefix(r.URL.Path, "/static/artifacts/") {
		candidatePaths = append(candidatePaths, r.URL.Path)
	}
	if h.ext != nil && fileCascadeID != "" {
		if cached := h.ext.lookupCascadeWorkspaces(fileCascadeID); len(cached) > 0 {
			candidatePaths = append(candidatePaths, cached...)
		}
	}

	var policyMap map[string]any
	if fileCascadeID != "" && extractCascadeIDFromQuery(q) == "" {
		policyMap = map[string]any{"cascadeId": fileCascadeID}
	}

	var overrideQuery *string
	if queryModified {
		enc := q.Encode()
		overrideQuery = &enc
		r.URL.RawQuery = enc
	}

	// Explicit node selector (?node=, ?mgy_node=, ?uri=...?mgy_node=, or EncodeNodePath):
	// resolve fail-closed and enforce DenyPaths + cascade workspace policy before forwarding.
	if chosenExplicit := firstNonEmpty(explicitNodeID, uriHintNodeID); chosenExplicit != "" {
		remoteNode, useRemote, status, pErr := h.resolveExplicitTargetNode(chosenExplicit, false, false, candidatePaths...)
		if pErr != nil {
			writeJSONError(w, status, pErr.Error())
			return
		}
		if !useRemote {
			local.ServeHTTP(w, r)
			return
		}
		if h.ext != nil {
			if err := h.ext.checkWorktreePRRemotePolicy(r.Context(), remoteNode, false, q, policyMap, candidatePaths); err != nil {
				writeJSONError(w, http.StatusForbidden, err.Error())
				return
			}
		}
		h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, nil, nil)
		return
	}

	targetNodeID := ""
	resolvedViaCascade := false
	// Resolve by explicit cascade_id / cascadeId or /brain/<cid>/ /static/artifacts/<cid>/ pattern.
	if fileCascadeID != "" {
		if nid, ok := h.lookupCascadeNode(fileCascadeID); ok {
			targetNodeID = nid
			resolvedViaCascade = true
		} else {
			if len(h.filteredRemoteNodes()) > 0 {
				h.refreshCascadeIndexQuick(r.Context())
				if nid, ok := h.lookupCascadeNode(fileCascadeID); ok {
					targetNodeID = nid
					resolvedViaCascade = true
				} else if nid, ok := h.probeHiddenCascadeNode(r.Context(), fileCascadeID); ok {
					targetNodeID = nid
					resolvedViaCascade = true
				}
			}
			if targetNodeID == "" && !h.opts.Headless && local != nil {
				if h.probeLocalCascade(r.Context(), local, fileCascadeID) {
					targetNodeID = LocalNodeID
					resolvedViaCascade = true
					h.indexCascade(fileCascadeID, LocalNodeID)
				}
			}
		}
	}

	// Resolve by unique workspace prefix match.
	if targetNodeID == "" && rawURI != "" {
		if nid, ok := h.lookupUniqueWorkspaceNode(rawURI); ok {
			targetNodeID = nid
		}
	}

	// Known local node -> serve locally.
	if strings.EqualFold(targetNodeID, LocalNodeID) {
		if h.opts.Headless {
			writeJSONError(w, http.StatusNotFound, "local node unavailable in headless hub mode")
			return
		}
		local.ServeHTTP(w, r)
		return
	}

	// Known remote node -> enforce policy and forward directly (fail closed).
	if targetNodeID != "" {
		node, ok := h.store.GetNode(targetNodeID)
		if !ok {
			if resolvedViaCascade {
				writeJSONError(w, http.StatusNotFound, fmt.Sprintf("node %s for cascade %s not found", targetNodeID, fileCascadeID))
				return
			}
		} else {
			if !node.Enabled {
				writeJSONError(w, http.StatusForbidden, fmt.Sprintf("node %s is disabled", node.Name))
				return
			}
			if err := h.checkNodePolicy(node, false, candidatePaths...); err != nil {
				writeJSONError(w, http.StatusForbidden, err.Error())
				return
			}
			if h.ext != nil {
				if err := h.ext.checkWorktreePRRemotePolicy(r.Context(), node, false, q, policyMap, candidatePaths); err != nil {
					writeJSONError(w, http.StatusForbidden, err.Error())
					return
				}
			}
			h.forwardHTTPToNode(w, r, node, "", overrideQuery, nil, nil)
			return
		}
	}

	// Ambiguous file path: if non-headless, check local first; if missing locally (or headless),
	// probe online remote nodes concurrently and serve the first 200/206 response!
	if !h.opts.Headless {
		if r.URL.Path == "/api/v1/files/raw" {
			// Avoid buffering large raw files when present locally: check path existence directly.
			if localPath, err := proxy.ResolveLocalFilePath(rawURI, q.Get("cascade_id")); err == nil {
				if st, sErr := os.Stat(localPath); sErr == nil && st.Mode().IsRegular() {
					local.ServeHTTP(w, r)
					return
				}
			}
		} else {
			rec := httptest.NewRecorder()
			local.ServeHTTP(rec, cloneLocalRequest(r, nil))
			if rec.Code == http.StatusOK || rec.Code == http.StatusPartialContent {
				copyResponseHeaders(w.Header(), rec.Header(), true)
				w.Header().Set("Content-Length", strconv.Itoa(rec.Body.Len()))
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			}
		}
	}

	// Fallback parallel probe across online remote nodes.
	// If any candidate node blocks candidatePaths via DenyPaths, fail closed with 403.
	remoteNodes := h.filteredRemoteNodes()
	if len(remoteNodes) == 0 {
		if !h.opts.Headless {
			local.ServeHTTP(w, r)
			return
		}
		writeJSONError(w, http.StatusNotFound, "file not found on any online node")
		return
	}

	var probeNodes []NodeConfig
	for _, n := range remoteNodes {
		if err := h.checkNodePolicy(n, false, candidatePaths...); err != nil {
			writeJSONError(w, http.StatusForbidden, err.Error())
			return
		}
		probeNodes = append(probeNodes, n)
	}

	probeCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	hitCh := make(chan NodeConfig, len(probeNodes))
	var wg sync.WaitGroup
	for _, n := range probeNodes {
		client, timeout, ok := h.cascadeProbeClientAndTimeout(n, h.listTimeout)
		if !ok || client == nil {
			continue
		}
		wg.Add(1)
		go func(node NodeConfig, cli *http.Client, to time.Duration) {
			defer wg.Done()
			nctx, ncancel := context.WithTimeout(probeCtx, to)
			defer ncancel()
			probeMethod := http.MethodGet
			if r.URL.Path == "/api/v1/files/raw" {
				probeMethod = http.MethodHead
			}
			code, _, _, err := h.doNodeRequest(nctx, cli, node, probeMethod, r.URL.Path, r.URL.RawQuery, nil, "")
			if err == nil && (code == http.StatusOK || code == http.StatusPartialContent) {
				select {
				case hitCh <- node:
					cancel()
				default:
				}
			}
		}(n, client, timeout)
	}
	go func() {
		wg.Wait()
		close(hitCh)
	}()

	if hitNode, ok := <-hitCh; ok {
		if err := h.checkNodePolicy(hitNode, false, candidatePaths...); err != nil {
			writeJSONError(w, http.StatusForbidden, err.Error())
			return
		}
		if h.ext != nil {
			if err := h.ext.checkWorktreePRRemotePolicy(r.Context(), hitNode, false, q, policyMap, candidatePaths); err != nil {
				writeJSONError(w, http.StatusForbidden, err.Error())
				return
			}
		}
		h.forwardHTTPToNode(w, r, hitNode, "", overrideQuery, nil, nil)
		return
	}

	if !h.opts.Headless {
		local.ServeHTTP(w, r)
		return
	}
	writeJSONError(w, http.StatusNotFound, "file not found on any online node")
}

// =========================================================================
// Phase 2D: Cross-Node Search, Background Tasks, & Permission Broadcast
// =========================================================================

func (h *Hub) handleAggregatedSearch(w http.ResponseWriter, r *http.Request, local http.Handler) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read search body")
		return
	}
	var req struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	_ = json.Unmarshal(bodyBytes, &req)

	multiNode := h.isMultiNode()
	remoteNodes := h.filteredRemoteNodes()
	includeLocal := h.includeLocalInAggregation()

	type searchNodeResult struct {
		nodeID   string
		nodeName string
		items    []proxy.ConversationSearchResult
	}
	var results []searchNodeResult
	var mu sync.Mutex
	var wg sync.WaitGroup

	collectResults := func(nodeID, nodeName string, raw []byte) {
		var parsed proxy.ConversationSearchResponse
		if json.Unmarshal(raw, &parsed) != nil {
			return
		}
		mu.Lock()
		results = append(results, searchNodeResult{
			nodeID:   nodeID,
			nodeName: nodeName,
			items:    parsed.Results,
		})
		mu.Unlock()
	}

	if includeLocal {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			local.ServeHTTP(rec, cloneLocalRequest(r, bodyBytes))
			if rec.Code == http.StatusOK {
				collectResults(LocalNodeID, h.localNodeDisplayName(), rec.Body.Bytes())
			}
		}()
	}

	for _, n := range remoteNodes {
		wg.Add(1)
		go func(node NodeConfig) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), h.listTimeout)
			defer cancel()
			code, _, respBody, reqErr := h.doNodeRequest(
				ctx, h.listClient, node, http.MethodPost,
				"/api/exa.language_server_pb.LanguageServerService/SearchConversations",
				"", bodyBytes, "application/json",
			)
			if reqErr == nil && code == http.StatusOK {
				collectResults(node.ID, node.Name, respBody)
			}
		}(n)
	}
	wg.Wait()

	okNodes := make(map[string]bool, len(results))
	reportedBy := make(map[string]map[string]bool)
	recordReported := func(cid, nid string) {
		if cid == "" {
			return
		}
		if reportedBy[cid] == nil {
			reportedBy[cid] = make(map[string]bool)
		}
		reportedBy[cid][nid] = true
	}
	for _, res := range results {
		okNodes[res.nodeID] = true
		for _, item := range res.items {
			recordReported(item.CascadeID, res.nodeID)
			recordReported(item.ParentConversationID, res.nodeID)
		}
	}

	var merged []proxy.ConversationSearchResult
	seen := make(map[string]bool)
	for _, res := range results {
		for _, item := range res.items {
			if item.CascadeID == "" {
				continue
			}
			// If an existing owner also returned this cascade, skip duplicate reports from non-owners.
			if prevOwner, exists := h.lookupCascadeNode(item.CascadeID); exists &&
				!strings.EqualFold(prevOwner, res.nodeID) && reportedBy[item.CascadeID][prevOwner] {
				continue
			}
			if seen[item.CascadeID] {
				continue
			}
			seen[item.CascadeID] = true
			if h.canIndexCascadeFromSweep(item.CascadeID, res.nodeID, reportedBy[item.CascadeID], okNodes) {
				h.indexCascadeIfUnownedOrSame(item.CascadeID, res.nodeID)
			}
			if item.ParentConversationID != "" &&
				h.canIndexCascadeFromSweep(item.ParentConversationID, res.nodeID, reportedBy[item.ParentConversationID], okNodes) {
				h.indexCascadeIfUnownedOrSame(item.ParentConversationID, res.nodeID)
			}
			if multiNode {
				item.WorkspaceName = prefixWorkspaceWithNode(res.nodeName, item.WorkspaceName)
			}
			merged = append(merged, item)
		}
	}

	sort.SliceStable(merged, func(i, j int) bool {
		return merged[i].LastModifiedTime > merged[j].LastModifiedTime
	})
	if req.Limit > 0 && len(merged) > req.Limit {
		merged = merged[:req.Limit]
	}
	if merged == nil {
		merged = []proxy.ConversationSearchResult{}
	}

	respBytes, _ := json.Marshal(proxy.ConversationSearchResponse{Results: merged})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connect-Protocol-Version", "1")
	w.Header().Set("Content-Length", strconv.Itoa(len(respBytes)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBytes)
}

func (h *Hub) handleAggregatedBackgroundTasks(w http.ResponseWriter, r *http.Request, local http.Handler) {
	multiNode := h.isMultiNode()
	remoteNodes := h.filteredRemoteNodes()
	includeLocal := h.includeLocalInAggregation()

	type taskNodeResult struct {
		nodeID   string
		nodeName string
		tasks    []proxy.GlobalBackgroundTaskItem
	}
	var results []taskNodeResult
	var mu sync.Mutex
	var wg sync.WaitGroup

	collectTasks := func(nodeID, nodeName string, raw []byte) {
		var env struct {
			Tasks []proxy.GlobalBackgroundTaskItem `json:"tasks"`
		}
		if json.Unmarshal(raw, &env) != nil {
			return
		}
		mu.Lock()
		results = append(results, taskNodeResult{
			nodeID:   nodeID,
			nodeName: nodeName,
			tasks:    env.Tasks,
		})
		mu.Unlock()
	}

	if includeLocal {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			local.ServeHTTP(rec, cloneLocalRequest(r, nil))
			if rec.Code == http.StatusOK {
				collectTasks(LocalNodeID, h.localNodeDisplayName(), rec.Body.Bytes())
			}
		}()
	}

	for _, n := range remoteNodes {
		wg.Add(1)
		go func(node NodeConfig) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), h.listTimeout)
			defer cancel()
			code, _, respBody, reqErr := h.doNodeRequest(ctx, h.listClient, node, http.MethodGet, "/gateway/tasks/background", "", nil, "")
			if reqErr == nil && code == http.StatusOK {
				collectTasks(node.ID, node.Name, respBody)
			}
		}(n)
	}
	wg.Wait()

	okNodes := make(map[string]bool, len(results))
	reportedBy := make(map[string]map[string]bool)
	for _, res := range results {
		okNodes[res.nodeID] = true
		for _, t := range res.tasks {
			if t.ConversationID != "" {
				if reportedBy[t.ConversationID] == nil {
					reportedBy[t.ConversationID] = make(map[string]bool)
				}
				reportedBy[t.ConversationID][res.nodeID] = true
			}
		}
	}

	var merged []proxy.GlobalBackgroundTaskItem
	for _, res := range results {
		for _, t := range res.tasks {
			if t.ConversationID != "" &&
				h.canIndexCascadeFromSweep(t.ConversationID, res.nodeID, reportedBy[t.ConversationID], okNodes) {
				h.indexCascadeIfUnownedOrSame(t.ConversationID, res.nodeID)
			}
			if t.TaskID != "" {
				if h.indexTaskIfUnownedOrSame(t.TaskID, res.nodeID) && h.ext != nil {
					h.ext.indexTaskMeta(t.TaskID, res.nodeID, t.ConversationID, t.LogURI)
				}
			}
			if t.LogURI != "" {
				h.indexTaskIfUnownedOrSame(t.LogURI, res.nodeID)
			}
			if multiNode {
				t.WorkspaceName = prefixWorkspaceWithNode(res.nodeName, t.WorkspaceName)
			}
			merged = append(merged, t)
		}
	}

	sort.SliceStable(merged, func(i, j int) bool {
		if merged[i].StartTime != merged[j].StartTime {
			return merged[i].StartTime > merged[j].StartTime
		}
		return merged[i].ConversationID < merged[j].ConversationID
	})
	if merged == nil {
		merged = []proxy.GlobalBackgroundTaskItem{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": merged})
}

func (h *Hub) handleBackgroundTaskLogRoute(w http.ResponseWriter, r *http.Request, local http.Handler) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 16*1024))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	var req struct {
		ConversationID string `json:"conversationId"`
		CascadeID      string `json:"cascadeId"`
		TaskID         string `json:"taskId"`
		LogURI         string `json:"logUri"`
	}
	_ = json.Unmarshal(bodyBytes, &req)
	var rawMap map[string]any
	if len(bodyBytes) > 0 {
		_ = json.Unmarshal(bodyBytes, &rawMap)
	}

	explicitNodeID, bodyModified, overrideQuery := extractNodeHintFromQueryOrMap(r, rawMap)
	uriHintNodeID := ""
	logURI := firstNonEmpty(strings.TrimSpace(req.LogURI), stringField(rawMap, "logUri"))
	if logURI != "" {
		if nid, clean, ok := h.decodeNodePathForRequest(logURI, explicitNodeID != ""); ok {
			uriHintNodeID = nid
			logURI = clean
			if rawMap != nil {
				rawMap["logUri"] = clean
				bodyModified = true
			}
		}
		if clean, nid, ok := StripNodeHintFromURI(logURI); ok {
			if uriHintNodeID == "" {
				uriHintNodeID = nid
			}
			logURI = clean
			if rawMap != nil {
				rawMap["logUri"] = clean
				bodyModified = true
			}
		}
	}
	if bodyModified && rawMap != nil {
		if patched, err := json.Marshal(rawMap); err == nil {
			bodyBytes = patched
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	r.ContentLength = int64(len(bodyBytes))

	taskID := firstNonEmpty(strings.TrimSpace(req.TaskID), stringField(rawMap, "taskId"))
	cid := firstNonEmpty(
		strings.TrimSpace(req.ConversationID),
		strings.TrimSpace(req.CascadeID),
		extractCascadeIDFromQuery(r.URL.Query()),
		extractCascadeIDFromMap(rawMap),
	)
	candidatePaths := extractCascadeCandidatePaths(r.URL.Query(), rawMap)
	if logURI != "" {
		candidatePaths = append(candidatePaths, logURI)
	}
	if h.ext != nil && taskID != "" {
		if meta, ok := h.ext.lookupTaskMeta(taskID); ok {
			if meta.logURI != "" {
				candidatePaths = append(candidatePaths, meta.logURI)
				if logURI == "" {
					logURI = meta.logURI
				}
			}
			if meta.conversationID != "" {
				if cached := h.ext.lookupCascadeWorkspaces(meta.conversationID); len(cached) > 0 {
					candidatePaths = append(candidatePaths, cached...)
				}
				if cid == "" {
					cid = meta.conversationID
				}
			}
		}
	}
	if h.ext != nil && cid != "" {
		if cached := h.ext.lookupCascadeWorkspaces(cid); len(cached) > 0 {
			candidatePaths = append(candidatePaths, cached...)
		}
	}

	if chosenExplicit := firstNonEmpty(explicitNodeID, uriHintNodeID); chosenExplicit != "" {
		remoteNode, useRemote, status, pErr := h.resolveExplicitTargetNode(chosenExplicit, false, false, candidatePaths...)
		if pErr != nil {
			writeJSONError(w, status, pErr.Error())
			return
		}
		if !useRemote {
			local.ServeHTTP(w, r)
			return
		}
		if status, err := h.enforceRemoteTaskLogPolicy(r.Context(), remoteNode, taskID, cid, logURI, r.URL.Query(), rawMap, candidatePaths); err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
		h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, bodyBytes, nil)
		return
	}

	var targetNodeID string
	if taskID != "" {
		if nid, ok := h.lookupTaskNode(taskID); ok {
			targetNodeID = nid
		} else if len(h.filteredRemoteNodes()) > 0 {
			h.refreshRemoteTaskIndex(r.Context())
			if nid, ok := h.lookupTaskNode(taskID); ok {
				targetNodeID = nid
			}
		}
	}
	if targetNodeID == "" && cid != "" {
		if nid, ok := h.lookupCascadeNode(cid); ok {
			targetNodeID = nid
		} else {
			if len(h.filteredRemoteNodes()) > 0 {
				h.refreshCascadeIndexQuick(r.Context())
				if nid, ok := h.lookupCascadeNode(cid); ok {
					targetNodeID = nid
				} else if nid, ok := h.probeHiddenCascadeNode(r.Context(), cid); ok {
					targetNodeID = nid
				}
			}
			if targetNodeID == "" && !h.opts.Headless && local != nil {
				if h.probeLocalCascade(r.Context(), local, cid) {
					targetNodeID = LocalNodeID
					h.indexCascade(cid, LocalNodeID)
				}
			}
		}
	}
	if targetNodeID == "" && logURI != "" {
		if nid, ok := h.lookupTaskNode(logURI); ok {
			targetNodeID = nid
		} else if nid, ok := h.lookupUniqueWorkspaceNode(logURI); ok {
			targetNodeID = nid
		}
	}

	if targetNodeID == LocalNodeID {
		if h.opts.Headless {
			writeJSONError(w, http.StatusNotFound, "local node unavailable in headless hub mode")
			return
		}
		local.ServeHTTP(w, r)
		return
	}
	if targetNodeID != "" {
		node, ok := h.store.GetNode(targetNodeID)
		if !ok {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("node %s not found", targetNodeID))
			return
		}
		if !node.Enabled {
			writeJSONError(w, http.StatusForbidden, fmt.Sprintf("node %s is disabled", node.Name))
			return
		}
		if status, err := h.enforceRemoteTaskLogPolicy(r.Context(), node, taskID, cid, logURI, r.URL.Query(), rawMap, candidatePaths); err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
		h.forwardHTTPToNode(w, r, node, "", overrideQuery, bodyBytes, nil)
		return
	}
	for _, n := range h.filteredRemoteNodes() {
		if err := h.checkNodePolicy(n, false, candidatePaths...); err != nil {
			writeJSONError(w, http.StatusForbidden, err.Error())
			return
		}
	}
	if h.opts.Headless && cid != "" {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("cascade not found: %s", cid))
		return
	}
	local.ServeHTTP(w, r)
}

func (h *Hub) handleHubPermissions(w http.ResponseWriter, r *http.Request, local http.Handler) {
	if r.Method == http.MethodGet {
		targetNodeID, _, overrideQuery := extractNodeHintFromQueryOrMap(r, nil)
		q := r.URL.Query()
		cascadeID := extractCascadeIDFromQuery(q)
		candidatePaths := extractCascadeCandidatePaths(q, nil)
		if h.ext != nil && cascadeID != "" {
			if cached := h.ext.lookupCascadeWorkspaces(cascadeID); len(cached) > 0 {
				candidatePaths = append(candidatePaths, cached...)
			}
		}
		if targetNodeID != "" {
			remoteNode, useRemote, status, err := h.resolveExplicitTargetNode(targetNodeID, false, false, candidatePaths...)
			if err != nil {
				writeJSONError(w, status, err.Error())
				return
			}
			if useRemote {
				if h.ext != nil {
					if err := h.ext.checkWorktreePRRemotePolicy(r.Context(), remoteNode, false, q, nil, candidatePaths); err != nil {
						writeJSONError(w, http.StatusForbidden, err.Error())
						return
					}
				}
				h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, nil, nil)
				return
			}
			local.ServeHTTP(w, r)
			return
		}
		if cascadeID != "" {
			resolvedID, found := h.lookupCascadeNode(cascadeID)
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
			remoteNode, useRemote, status, err := h.resolveNodeSelection(resolvedID, true, false, candidatePaths...)
			if err != nil {
				writeJSONError(w, status, err.Error())
				return
			}
			if useRemote {
				if h.ext != nil {
					if err := h.ext.checkWorktreePRRemotePolicy(r.Context(), remoteNode, false, q, nil, candidatePaths); err != nil {
						writeJSONError(w, http.StatusForbidden, err.Error())
						return
					}
				}
				h.forwardHTTPToNode(w, r, remoteNode, "", overrideQuery, nil, nil)
				return
			}
			local.ServeHTTP(w, r)
			return
		}
		if remote, useRemote := h.pickTargetForAction(false); useRemote {
			h.forwardHTTPToNode(w, r, remote, "", overrideQuery, nil, nil)
			return
		}
		local.ServeHTTP(w, r)
		return
	}
	if r.Method != http.MethodPost {
		local.ServeHTTP(w, r)
		return
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read permissions body")
		return
	}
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
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	r.ContentLength = int64(len(bodyBytes))

	if targetNodeID != "" {
		remoteNode, useRemote, status, err := h.resolveExplicitTargetNode(targetNodeID, true, false)
		if err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
		if useRemote {
			h.forwardHTTPToNode(w, cloneLocalRequest(r, bodyBytes), remoteNode, "", overrideQuery, bodyBytes, nil)
			return
		}
		local.ServeHTTP(w, cloneLocalRequest(r, bodyBytes))
		return
	}

	// Broadcast permission update to all filtered writable remote nodes concurrently.
	remoteNodes := h.filteredRemoteNodes()
	var firstRemoteBody []byte
	var firstRemoteStatus int
	readOnlySkipped := 0
	writableTargets := 0
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, n := range remoteNodes {
		if n.ReadOnly {
			readOnlySkipped++
			continue
		}
		writableTargets++
		wg.Add(1)
		go func(node NodeConfig) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), h.listTimeout)
			defer cancel()
			code, _, respBody, reqErr := h.doNodeRequest(ctx, h.listClient, node, http.MethodPost, "/gateway/permissions", "", bodyBytes, "application/json")
			if reqErr != nil {
				slog.Warn("[Hub] Failed to sync permissions to node", "node", node.ID, "err", reqErr)
				return
			}
			mu.Lock()
			if firstRemoteStatus == 0 && code >= 200 && code < 300 {
				firstRemoteStatus = code
				firstRemoteBody = respBody
			}
			mu.Unlock()
		}(n)
	}

	if h.includeLocalInAggregation() {
		rec := httptest.NewRecorder()
		local.ServeHTTP(rec, cloneLocalRequest(r, bodyBytes))
		wg.Wait()
		copyResponseHeaders(w.Header(), rec.Header(), true)
		w.Header().Set("Content-Length", strconv.Itoa(rec.Body.Len()))
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}

	wg.Wait()
	if firstRemoteStatus > 0 {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(firstRemoteBody)))
		w.WriteHeader(firstRemoteStatus)
		_, _ = w.Write(firstRemoteBody)
		return
	}
	if writableTargets == 0 && readOnlySkipped > 0 {
		writeJSONError(w, http.StatusForbidden, "all target nodes are read-only")
		return
	}
	writeJSONError(w, http.StatusBadGateway, "no online nodes accepted permission update")
}

func (h *Hub) handleHubAIAssistModels(w http.ResponseWriter, r *http.Request, local http.Handler) {
	var bodyBytes []byte
	if r.Body != nil && r.Method == http.MethodPost {
		var err error
		bodyBytes, err = io.ReadAll(io.LimitReader(r.Body, 32*1024))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "failed to read ai-assist models body")
			return
		}
	}
	remote, useRemote, patchedBody, overrideQuery, status, err := h.resolveAIAssistTarget(r, bodyBytes, false)
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	if patchedBody != nil {
		r.Body = io.NopCloser(bytes.NewReader(patchedBody))
		r.ContentLength = int64(len(patchedBody))
	}
	if useRemote {
		h.forwardHTTPToNode(w, r, remote, "", overrideQuery, patchedBody, nil)
		return
	}
	local.ServeHTTP(w, r)
}

func (h *Hub) handleHubAIAssistPrefs(w http.ResponseWriter, r *http.Request, local http.Handler) {
	if r.Method == http.MethodGet {
		remote, useRemote, _, overrideQuery, status, err := h.resolveAIAssistTarget(r, nil, false)
		if err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
		if useRemote {
			h.forwardHTTPToNode(w, r, remote, "", overrideQuery, nil, nil)
			return
		}
		local.ServeHTTP(w, r)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodPatch && r.Method != http.MethodPut {
		local.ServeHTTP(w, r)
		return
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 32*1024))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed to read ai-assist prefs body")
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	r.ContentLength = int64(len(bodyBytes))

	// Never broadcast custom API keys or live connection tests across LAN nodes (avoids replicating
	// plaintext secrets to peer disks and hitting the 1.5s listTimeout during upstream LLM pings).
	var sensitiveCheck struct {
		NodeID         string  `json:"nodeId"`
		EngineMode     *string `json:"engineMode"`
		CustomBaseURL  *string `json:"customBaseUrl"`
		CustomModel    *string `json:"customModel"`
		CustomAPIKey   *string `json:"customApiKey"`
		TestConnection *bool   `json:"testConnection"`
	}
	_ = json.Unmarshal(bodyBytes, &sensitiveCheck)
	hasExplicitNode := firstNonEmpty(r.URL.Query().Get("node"), r.URL.Query().Get(nodeURIQueryParam), sensitiveCheck.NodeID) != ""
	isSensitive := sensitiveCheck.EngineMode != nil ||
		sensitiveCheck.CustomBaseURL != nil ||
		sensitiveCheck.CustomModel != nil ||
		sensitiveCheck.CustomAPIKey != nil ||
		(sensitiveCheck.TestConnection != nil && *sensitiveCheck.TestConnection)
	if hasExplicitNode || isSensitive {
		remote, useRemote, patchedBody, overrideQuery, status, err := h.resolveAIAssistTarget(r, bodyBytes, true)
		if err != nil {
			writeJSONError(w, status, err.Error())
			return
		}
		if useRemote {
			h.forwardHTTPToNode(w, cloneLocalRequest(r, patchedBody), remote, "", overrideQuery, patchedBody, nil)
			return
		}
		local.ServeHTTP(w, cloneLocalRequest(r, patchedBody))
		return
	}

	// Broadcast AI Assist preference changes to all enabled writable remote nodes concurrently,
	// preserving Accept-Language so each node resolves auto-locale cleanly.
	remoteNodes := h.store.ListNodes()
	var firstRemoteBody []byte
	var firstRemoteStatus int
	readOnlySkipped := 0
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, n := range remoteNodes {
		if !n.Enabled {
			continue
		}
		if n.ReadOnly {
			readOnlySkipped++
			continue
		}
		wg.Add(1)
		go func(node NodeConfig) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), h.listTimeout)
			defer cancel()
			targetURL, uErr := buildNodeURL(node.BaseURL, "/gateway/ai-assist/prefs", r.URL.RawQuery)
			if uErr != nil {
				return
			}
			req, reqErr := http.NewRequestWithContext(ctx, r.Method, targetURL, bytes.NewReader(bodyBytes))
			if reqErr != nil {
				return
			}
			h.applyNodeHeaders(req.Header, r.Header, node)
			req.Header.Set("Content-Type", "application/json")
			resp, doErr := h.listClient.Do(req)
			if doErr != nil {
				slog.Warn("[Hub] Failed to sync AI Assist prefs to node", "node", node.ID, "err", doErr)
				return
			}
			defer resp.Body.Close()
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
			mu.Lock()
			if firstRemoteStatus == 0 && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				firstRemoteStatus = resp.StatusCode
				firstRemoteBody = respBody
			}
			mu.Unlock()
		}(n)
	}

	if !h.opts.Headless {
		rec := httptest.NewRecorder()
		local.ServeHTTP(rec, cloneLocalRequest(r, bodyBytes))
		wg.Wait()
		copyResponseHeaders(w.Header(), rec.Header(), true)
		w.Header().Set("Content-Length", strconv.Itoa(rec.Body.Len()))
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}

	wg.Wait()
	if firstRemoteStatus > 0 {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(firstRemoteBody)))
		w.WriteHeader(firstRemoteStatus)
		_, _ = w.Write(firstRemoteBody)
		return
	}
	if readOnlySkipped > 0 {
		writeJSONError(w, http.StatusForbidden, "all target nodes are read-only")
		return
	}
	writeJSONError(w, http.StatusBadGateway, "no online nodes accepted AI Assist preference update")
}
