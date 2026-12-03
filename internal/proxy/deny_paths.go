package proxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// HeaderHubDenyPaths carries base64url-encoded JSON []string of Hub-configured deny_paths
// on trusted Hub-to-Node forwarded requests so node-side file traversal and search skip them.
const HeaderHubDenyPaths = "X-Mgy-Deny-Paths"

type denyPathsCtxKey struct{}

// EncodeDenyPathsHeader encodes a list of restricted directory paths into an ASCII-safe HTTP header value.
func EncodeDenyPathsHeader(paths []string) string {
	cleaned := make([]string, 0, len(paths))
	for _, p := range paths {
		if t := strings.TrimSpace(p); t != "" {
			cleaned = append(cleaned, t)
		}
	}
	if len(cleaned) == 0 {
		return ""
	}
	raw, err := json.Marshal(cleaned)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// DecodeDenyPathsHeader decodes an X-Mgy-Deny-Paths header value back into raw path entries.
func DecodeDenyPathsHeader(hdr string) []string {
	hdr = strings.TrimSpace(hdr)
	if hdr == "" {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(hdr)
	if err != nil {
		return nil
	}
	var out []string
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	cleaned := make([]string, 0, len(out))
	for _, p := range out {
		if t := strings.TrimSpace(p); t != "" {
			cleaned = append(cleaned, t)
		}
	}
	return cleaned
}

// WithDenyPaths stores normalized deny_paths rules in ctx for node-side enforcement.
func WithDenyPaths(ctx context.Context, paths []string) context.Context {
	if len(paths) == 0 {
		return ctx
	}
	expanded := expandNormalizedDenyPaths(paths)
	if len(expanded) == 0 {
		return ctx
	}
	return context.WithValue(ctx, denyPathsCtxKey{}, expanded)
}

// DenyPathsFromContext retrieves normalized deny_paths rules from ctx.
func DenyPathsFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	if list, ok := ctx.Value(denyPathsCtxKey{}).([]string); ok && len(list) > 0 {
		return list
	}
	return nil
}

// DenyPathsFromRequest collects deny_paths from request context, trusted Hub forwarding headers,
// and optional local MGY_NODE_DENY_PATHS environment variable.
func DenyPathsFromRequest(r *http.Request) []string {
	var raw []string
	if r != nil {
		if existing := DenyPathsFromContext(r.Context()); len(existing) > 0 {
			raw = append(raw, existing...)
		}
		if r.Header.Get("X-Mgy-Hub-Forwarded") == "1" {
			if hdr := r.Header.Get(HeaderHubDenyPaths); hdr != "" {
				raw = append(raw, DecodeDenyPathsHeader(hdr)...)
			}
		}
	}
	if envDeny := strings.TrimSpace(os.Getenv("MGY_NODE_DENY_PATHS")); envDeny != "" {
		for _, part := range strings.Split(envDeny, ",") {
			if t := strings.TrimSpace(part); t != "" {
				raw = append(raw, t)
			}
		}
	}
	return expandNormalizedDenyPaths(raw)
}

func withRequestDenyPaths(r *http.Request) *http.Request {
	if r == nil {
		return nil
	}
	if dp := DenyPathsFromRequest(r); len(dp) > 0 {
		return r.WithContext(WithDenyPaths(r.Context(), dp))
	}
	return r
}

func normalizeDenyPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(s), "file://") {
		s = uriToFilePath(s)
	}
	s = strings.ReplaceAll(s, "\\", "/")
	s = path.Clean(s)
	if len(s) > 1 {
		s = strings.TrimRight(s, "/")
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		s = strings.ToLower(s)
	}
	return s
}

func expandNormalizedDenyPaths(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raw)*2)
	out := make([]string, 0, len(raw)*2)
	add := func(p string) {
		norm := normalizeDenyPath(p)
		if norm == "" || seen[norm] {
			return
		}
		seen[norm] = true
		out = append(out, norm)
	}
	for _, entry := range raw {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		add(entry)
		fsPath := entry
		if strings.HasPrefix(strings.ToLower(fsPath), "file://") {
			fsPath = uriToFilePath(fsPath)
		}
		if resolved, err := filepath.EvalSymlinks(fsPath); err == nil && resolved != "" {
			add(resolved)
		} else if prefixResolved := evalSymlinksExistingPrefix(fsPath); prefixResolved != "" && prefixResolved != fsPath {
			add(prefixResolved)
		}
	}
	return out
}

// IsPathDenied reports whether candidate (or its symlink-resolved real path) falls under any deny_paths entry.
func IsPathDenied(denyPaths []string, candidate string) bool {
	if len(denyPaths) == 0 || strings.TrimSpace(candidate) == "" {
		return false
	}
	candidates := []string{normalizeDenyPath(candidate)}
	fsPath := strings.TrimSpace(candidate)
	if strings.HasPrefix(strings.ToLower(fsPath), "file://") {
		fsPath = uriToFilePath(fsPath)
	}
	if resolved, err := filepath.EvalSymlinks(fsPath); err == nil && resolved != "" {
		if rn := normalizeDenyPath(resolved); rn != "" && rn != candidates[0] {
			candidates = append(candidates, rn)
		}
	} else if prefixResolved := evalSymlinksExistingPrefix(fsPath); prefixResolved != "" && prefixResolved != fsPath {
		if rn := normalizeDenyPath(prefixResolved); rn != "" && rn != candidates[0] {
			candidates = append(candidates, rn)
		}
	}
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		for _, dn := range denyPaths {
			if dn == "" {
				continue
			}
			if dn == "/" || cand == dn || strings.HasPrefix(cand, dn+"/") {
				return true
			}
		}
	}
	return false
}

// IsPathOrDescendantDenied reports whether candidate itself is denied OR any deny_paths
// rule sits inside candidate (e.g. candidate is "." / repo root / parent dir containing a denied subdir).
func IsPathOrDescendantDenied(denyPaths []string, candidate string) bool {
	if len(denyPaths) == 0 || strings.TrimSpace(candidate) == "" {
		return false
	}
	if IsPathDenied(denyPaths, candidate) {
		return true
	}
	candidates := []string{normalizeDenyPath(candidate)}
	fsPath := strings.TrimSpace(candidate)
	if strings.HasPrefix(strings.ToLower(fsPath), "file://") {
		fsPath = uriToFilePath(fsPath)
	}
	if resolved, err := filepath.EvalSymlinks(fsPath); err == nil && resolved != "" {
		if rn := normalizeDenyPath(resolved); rn != "" && rn != candidates[0] {
			candidates = append(candidates, rn)
		}
	} else if prefixResolved := evalSymlinksExistingPrefix(fsPath); prefixResolved != "" && prefixResolved != fsPath {
		if rn := normalizeDenyPath(prefixResolved); rn != "" && rn != candidates[0] {
			candidates = append(candidates, rn)
		}
	}
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		for _, dn := range denyPaths {
			if dn == "" {
				continue
			}
			if cand == "/" || dn == cand || strings.HasPrefix(dn, cand+"/") {
				return true
			}
		}
	}
	return false
}

// IsPathDeniedInContext checks whether candidate is blocked by deny_paths attached to ctx.
func IsPathDeniedInContext(ctx context.Context, candidate string) bool {
	return IsPathDenied(DenyPathsFromContext(ctx), candidate)
}

// IsPathOrDescendantDeniedInContext checks whether candidate or any descendant is blocked by deny_paths attached to ctx.
func IsPathOrDescendantDeniedInContext(ctx context.Context, candidate string) bool {
	return IsPathOrDescendantDenied(DenyPathsFromContext(ctx), candidate)
}
