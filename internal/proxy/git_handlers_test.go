package proxy

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 以下两个辅助函数被本文件和后续的 handler 测试共用。
func newFakeLSProxy(t *testing.T, handler http.HandlerFunc) *Proxy {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	p := &Proxy{shortClient: srv.Client(), mediumClient: srv.Client(), longClient: srv.Client()}
	p.SetTestUpstream(srv.Listener.Addr().(*net.TCPAddr).Port, "test-token")
	return p
}

func postJSON(t *testing.T, h http.HandlerFunc, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	h(w, req)
	return w
}

// fakeLSWithWorkspace answers GetAllCascadeTrajectories with one cascade bound to dir.

func fakeLSWithWorkspace(t *testing.T, cascadeID, dirURI string) *Proxy {
	return newFakeLSProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"trajectorySummaries": map[string]interface{}{
				cascadeID: map[string]interface{}{
					"workspaces": []map[string]interface{}{{"workspaceFolderAbsoluteUri": dirURI}},
				},
			},
		})
	})
}

func TestHandleGitStatusAndCommit_EndToEnd(t *testing.T) {
	root := newTestRepo(t)
	writeTestFile(t, root, "a.txt", "changed\n")
	writeTestFile(t, root, "new.txt", "n\n")
	p := fakeLSWithWorkspace(t, "casc-1", "file://"+root)

	w := postJSON(t, p.HandleGitStatus, "/gateway/git/status", `{"cascadeId":"casc-1"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
	var st GitStatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Branch != "main" || len(st.Files) != 2 || st.Clean {
		t.Fatalf("unexpected status: %+v", st)
	}

	// 非法路径被拒
	w = postJSON(t, p.HandleGitCommit, "/gateway/git/commit", `{"cascadeId":"casc-1","message":"m","paths":["--all"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad path => %d %s", w.Code, w.Body.String())
	}

	w = postJSON(t, p.HandleGitCommit, "/gateway/git/commit", `{"cascadeId":"casc-1","message":"feat: add","paths":["new.txt"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("commit: %d %s", w.Code, w.Body.String())
	}
	var cr GitCommitResponse
	_ = json.Unmarshal(w.Body.Bytes(), &cr)
	if !cr.Committed || cr.CommitID == "" || cr.Pushed {
		t.Fatalf("unexpected commit result: %+v", cr)
	}

	// 带 push 但没有 remote：提交成功，pushError 非空，HTTP 仍是 200 以便客户端提供重试
	w = postJSON(t, p.HandleGitCommit, "/gateway/git/commit", `{"cascadeId":"casc-1","message":"fix: a","push":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("commit+push: %d %s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &cr)
	if !cr.Committed || cr.Pushed || cr.PushError == "" {
		t.Fatalf("push failure must be reported separately: %+v", cr)
	}
	if st2, _ := gitStatus(context.Background(), root); !st2.Clean {
		t.Fatalf("tree should be clean after commits: %+v", st2.Files)
	}
}

func TestHandleGit_NotARepoAndPureChat(t *testing.T) {
	requireGit(t)
	t.Setenv("GIT_CEILING_DIRECTORIES", "/")
	plain := t.TempDir()
	p := fakeLSWithWorkspace(t, "casc-2", "file://"+plain)
	if w := postJSON(t, p.HandleGitStatus, "/x", `{"cascadeId":"casc-2"}`); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("non-repo => %d %s", w.Code, w.Body.String())
	}
	// 会话不存在 / 没有工作区（纯对话）
	if w := postJSON(t, p.HandleGitStatus, "/x", `{"cascadeId":"unknown"}`); w.Code == http.StatusOK {
		t.Errorf("unknown cascade must not succeed")
	}
}

func TestHandleGitStatus_WithGitHubPullRequests(t *testing.T) {
	root := newTestRepo(t)
	prCalls := 0
	p := newFakeLSProxy(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"trajectorySummaries": map[string]interface{}{
					"casc-pr": map[string]interface{}{
						"workspaces": []map[string]interface{}{{"workspaceFolderAbsoluteUri": localPathToFileURI(root)}},
					},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/GetGitHubPullRequests"):
			prCalls++
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"workspaces": []map[string]interface{}{
					{
						"workspaceUri": localPathToFileURI(root),
						"target": map[string]interface{}{
							"host":   "github.com",
							"owner":  "GHSaiMo",
							"repo":   "antigravity-mobile",
							"branch": "main",
						},
						"pullRequests": []map[string]interface{}{
							{
								"ref": map[string]interface{}{
									"host":   "github.com",
									"owner":  "GHSaiMo",
									"repo":   "antigravity-mobile",
									"number": 42,
								},
								"url":         "https://github.com/GHSaiMo/antigravity-mobile/pull/42",
								"title":       "feat: support Antigravity 2.30.0 RPCs",
								"state":       "GITHUB_PULL_REQUEST_STATE_OPEN",
								"authorLogin": "hal9000",
								"headRefName": "feat/2.30",
								"baseRefName": "main",
							},
							{
								"ref": map[string]interface{}{
									"number": 41,
								},
								"url":   "https://github.com/GHSaiMo/antigravity-mobile/pull/41",
								"title": "wip: draft pr",
								"state": 2,
							},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	})

	w := postJSON(t, p.HandleGitStatus, "/gateway/git/status", `{"cascadeId":"casc-pr"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
	var st GitStatusResponse
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.GitHubTarget == nil || st.GitHubTarget.Owner != "GHSaiMo" || st.GitHubTarget.Repo != "antigravity-mobile" {
		t.Fatalf("unexpected githubTarget: %+v", st.GitHubTarget)
	}
	if len(st.PullRequests) != 2 {
		t.Fatalf("expected 2 PRs, got %+v", st.PullRequests)
	}
	if st.PullRequests[0].Number != 42 || st.PullRequests[0].State != "OPEN" || st.PullRequests[0].HeadRefName != "feat/2.30" {
		t.Fatalf("unexpected first PR: %+v", st.PullRequests[0])
	}
	if st.PullRequests[1].Number != 41 || st.PullRequests[1].State != "DRAFT" {
		t.Fatalf("unexpected second PR: %+v", st.PullRequests[1])
	}

	// Second call within TTL should hit cache
	_ = postJSON(t, p.HandleGitStatus, "/gateway/git/status", `{"cascadeId":"casc-pr"}`)
	if prCalls != 1 {
		t.Fatalf("expected 1 upstream GetGitHubPullRequests call due to cache, got %d", prCalls)
	}
}

func TestGitActionsEnforceDenyPaths_StatusCommitAllPushAndDiscard(t *testing.T) {
	root := newTestRepo(t)

	// Set up a bare local remote and push initial commit so upstream tracking is configured.
	bareRemote := t.TempDir()
	if out, err := exec.Command("git", "init", "--bare", bareRemote).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v (%s)", err, string(out))
	}
	if out, err := exec.Command("git", "-C", root, "remote", "add", "origin", bareRemote).CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v (%s)", err, string(out))
	}
	if out, err := exec.Command("git", "-C", root, "push", "-u", "origin", "main").CombinedOutput(); err != nil {
		t.Fatalf("initial git push: %v (%s)", err, string(out))
	}

	writeTestFile(t, root, filepath.Join("app", "ok.txt"), "allowed change\n")
	writeTestFile(t, root, filepath.Join("secrets", "prod.key"), "SUPER_SECRET_KEY\n")

	deniedDir := filepath.Join(root, "secrets")
	denyHeader := EncodeDenyPathsHeader([]string{deniedDir})
	p := fakeLSWithWorkspace(t, "casc-deny", localPathToFileURI(root))

	postWithDeny := func(h http.HandlerFunc, reqPath, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, reqPath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Mgy-Hub-Forwarded", "1")
		req.Header.Set(HeaderHubDenyPaths, denyHeader)
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec
	}

	// 1. HandleGitStatus must filter out secrets/prod.key while keeping app/ok.txt.
	stRec := postWithDeny(p.HandleGitStatus, "/gateway/git/status?refresh=1", `{"cascadeId":"casc-deny"}`)
	if stRec.Code != http.StatusOK {
		t.Fatalf("HandleGitStatus expected 200, got %d (%s)", stRec.Code, stRec.Body.String())
	}
	var st GitStatusResponse
	if err := json.Unmarshal(stRec.Body.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if len(st.Files) != 1 || st.Files[0].Path != "app/ok.txt" {
		t.Fatalf("expected only app/ok.txt in filtered git status, got %+v", st.Files)
	}

	// 2. Explicit commit targeting secrets/prod.key must be rejected with 403.
	explicitRec := postWithDeny(p.HandleGitCommit, "/gateway/git/commit", `{"cascadeId":"casc-deny","message":"leak","paths":["secrets/prod.key"]}`)
	if explicitRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 committing denied path, got %d (%s)", explicitRec.Code, explicitRec.Body.String())
	}

	// 3. "Commit All" (paths omitted) + push:true must commit & push ONLY app/ok.txt,
	//    leaving secrets/prod.key uncommitted and absent from the bare remote.
	allRec := postWithDeny(p.HandleGitCommit, "/gateway/git/commit", `{"cascadeId":"casc-deny","message":"commit allowed","push":true}`)
	if allRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on commit-all of allowed files, got %d (%s)", allRec.Code, allRec.Body.String())
	}
	var cr GitCommitResponse
	_ = json.Unmarshal(allRec.Body.Bytes(), &cr)
	if !cr.Committed || !cr.Pushed {
		t.Fatalf("expected committed+pushed for allowed file, got %+v", cr)
	}
	remoteFiles, err := exec.Command("git", "--git-dir", bareRemote, "show", "--pretty=format:", "--name-only", "main").CombinedOutput()
	if err != nil {
		t.Fatalf("inspect remote HEAD: %v (%s)", err, string(remoteFiles))
	}
	if !strings.Contains(string(remoteFiles), "app/ok.txt") || strings.Contains(string(remoteFiles), "secrets/prod.key") {
		t.Fatalf("remote HEAD must contain ONLY app/ok.txt and NEVER secrets/prod.key, got %q", string(remoteFiles))
	}

	// 4. Pre-staging secrets/prod.key locally when no allowed files changed -> commit MUST return 403 and not commit it.
	if out, err := exec.Command("git", "-C", root, "add", "secrets/prod.key").CombinedOutput(); err != nil {
		t.Fatalf("pre-stage secret: %v (%s)", err, string(out))
	}
	preStagedRec := postWithDeny(p.HandleGitCommit, "/gateway/git/commit", `{"cascadeId":"casc-deny","message":"should fail"}`)
	if preStagedRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when only denied file is staged, got %d (%s)", preStagedRec.Code, preStagedRec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "secrets", "prod.key")); err != nil {
		t.Fatalf("secrets/prod.key should still exist on disk: %v", err)
	}

	// 5. HandleGitExtra /gateway/git/discard targeting secrets/prod.key must return 403 and leave file untouched.
	t.Setenv("MULTIGRAVITY_ALLOWED_WORKSPACES", root)
	discardRec := postWithDeny(p.HandleGitExtra, "/gateway/git/discard", `{"cascadeId":"casc-deny","repoPath":"`+filepath.ToSlash(root)+`","paths":["secrets/prod.key"]}`)
	if discardRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 discarding denied path, got %d (%s)", discardRec.Code, discardRec.Body.String())
	}
	if b, err := os.ReadFile(filepath.Join(root, "secrets", "prod.key")); err != nil || !strings.Contains(string(b), "SUPER_SECRET_KEY") {
		t.Fatalf("secrets/prod.key was altered by denied discard: err=%v content=%q", err, string(b))
	}
}

// TestAuditR3_DenyPathsRootGitHistoryCheckoutDiscardWorktreeSnapshotsArchiveAndMkdir verifies P1-6 and P1-7.
func TestAuditR3_DenyPathsRootGitHistoryCheckoutDiscardWorktreeSnapshotsArchiveAndMkdir(t *testing.T) {
	// 1. Root deny path "/" must block any absolute path.
	if !IsPathDenied(expandNormalizedDenyPaths([]string{"/"}), "/etc/passwd") {
		t.Fatalf("expected deny_paths=[\"/\"] to block /etc/passwd")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ALLOWED_WORKSPACE_ROOTS", "")
	t.Setenv("MULTIGRAVITY_ALLOWED_WORKSPACE_ROOTS", "")
	resetWorkspaceRootsForTest()
	t.Cleanup(resetWorkspaceRootsForTest)

	root := filepath.Join(home, "repo-r3")
	bareRemote := filepath.Join(home, "remote-r3.git")
	if err := os.MkdirAll(filepath.Join(root, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "parent", "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	runCmd := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	if out, err := exec.Command("git", "init", "--bare", bareRemote).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v (%s)", err, string(out))
	}
	runCmd(root, "init", "-b", "main")
	runCmd(root, "config", "user.email", "test@example.com")
	runCmd(root, "config", "user.name", "Test")
	runCmd(root, "remote", "add", "origin", bareRemote)

	_ = os.WriteFile(filepath.Join(root, "app", "base.txt"), []byte("v1\n"), 0o644)
	runCmd(root, "add", ".")
	runCmd(root, "commit", "-m", "init")
	runCmd(root, "push", "-u", "origin", "main")

	// Create branch "secret-branch" that adds parent/secrets/branch.key, then switch back to main.
	runCmd(root, "checkout", "-b", "secret-branch")
	_ = os.WriteFile(filepath.Join(root, "parent", "secrets", "branch.key"), []byte("BRANCH_SECRET\n"), 0o644)
	runCmd(root, "add", ".")
	runCmd(root, "commit", "-m", "add branch secret")
	runCmd(root, "checkout", "main")

	// Commit 1 adds parent/secrets/transient.key; Commit 2 deletes it (net diff origin/main..HEAD has NO secret!).
	if err := os.MkdirAll(filepath.Join(root, "parent", "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "parent", "secrets", "transient.key"), []byte("LEAK_IN_HISTORY\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(root, "add", ".")
	runCmd(root, "commit", "-m", "add transient secret")
	_ = os.Remove(filepath.Join(root, "parent", "secrets", "transient.key"))
	runCmd(root, "add", "-A")
	runCmd(root, "commit", "-m", "remove transient secret")
	_ = os.MkdirAll(filepath.Join(root, "parent", "secrets"), 0o755)

	deniedSubdir := filepath.Join(root, "parent", "secrets")
	denyHdr := EncodeDenyPathsHeader([]string{deniedSubdir})

	p := newFakeLSProxy(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/GetAllCascadeTrajectories"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"trajectorySummaries":{"casc-r3":{"workspaces":[{"workspaceFolderAbsoluteUri":"` + filePathToURI(root) + `"}]}}}`))
		case strings.HasSuffix(r.URL.Path, "/GetArtifactSnapshots"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"artifactSnapshots":[` +
				`{"artifactName":"ok.md","artifactAbsoluteUri":"` + filePathToURI(filepath.Join(root, "app", "ok.md")) + `","content":"ok"},` +
				`{"artifactName":"secret.md","artifactAbsoluteUri":"` + filePathToURI(filepath.Join(deniedSubdir, "secret.md")) + `","content":"TOPSECRET"}` +
				`]}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	})

	reqWithDeny := func(method, path, body string) *http.Request {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Mgy-Hub-Forwarded", "1")
		req.Header.Set(HeaderHubDenyPaths, denyHdr)
		return req
	}

	// 2. gitPush MUST inspect full commit history (git log) and reject pushing the add+delete secret commits with 403!
	pushRec := httptest.NewRecorder()
	p.HandleGitPush(pushRec, reqWithDeny(http.MethodPost, "/gateway/git/push", `{"cascadeId":"casc-r3"}`))
	if pushRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 pushing add+delete secret history, got %d (%s)", pushRec.Code, pushRec.Body.String())
	}

	// 3. /gateway/git/checkout switching to branch touching denied subdir -> 403!
	coRec := httptest.NewRecorder()
	p.HandleGitExtra(coRec, reqWithDeny(http.MethodPost, "/gateway/git/checkout",
		`{"cascadeId":"casc-r3","repoPath":"`+filepath.ToSlash(root)+`","branch":"secret-branch"}`))
	if coRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 checking out branch touching denied subdir, got %d (%s)", coRec.Code, coRec.Body.String())
	}

	// 4. /gateway/git/discard targeting parent dir ("parent") or "." containing denied subdir -> 403!
	for _, target := range []string{"parent", "."} {
		dRec := httptest.NewRecorder()
		p.HandleGitExtra(dRec, reqWithDeny(http.MethodPost, "/gateway/git/discard",
			`{"cascadeId":"casc-r3","repoPath":"`+filepath.ToSlash(root)+`","paths":["`+target+`"]}`))
		if dRec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 discarding %q enclosing denied subdir, got %d (%s)", target, dRec.Code, dRec.Body.String())
		}
	}

	// 5. HandleWorktree create on repo enclosing denied subdir -> 403!
	wtRec := httptest.NewRecorder()
	p.HandleWorktree(wtRec, reqWithDeny(http.MethodPost, "/gateway/worktree/create",
		`{"repoUri":"`+filePathToURI(root)+`","worktreeName":"wt-leak"}`))
	if wtRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 creating worktree for repo with denied subdir, got %d (%s)", wtRec.Code, wtRec.Body.String())
	}

	// 6. HandleArtifactSnapshots strips denied snapshot entries and blocks denied filter URI.
	snapRec := httptest.NewRecorder()
	p.HandleArtifactSnapshots(snapRec, reqWithDeny(http.MethodGet, "/gateway/artifacts/snapshots?cascadeId=casc-r3", ""))
	if snapRec.Code != http.StatusOK {
		t.Fatalf("HandleArtifactSnapshots got %d (%s)", snapRec.Code, snapRec.Body.String())
	}
	if !strings.Contains(snapRec.Body.String(), "ok.md") || strings.Contains(snapRec.Body.String(), "TOPSECRET") {
		t.Fatalf("expected denied artifact snapshot stripped, got %s", snapRec.Body.String())
	}

	// 7. HandleWeChatChatArchive & HandleZipEntry reject zip files under denied dir (direct and via symlink).
	zipPath := filepath.Join(deniedSubdir, "chat.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	ew, _ := zw.Create("msg.txt")
	_, _ = ew.Write([]byte("secret chat"))
	_ = zw.Close()
	_ = zf.Close()

	symZip := filepath.Join(root, "app", "link.zip")
	_ = os.Symlink(zipPath, symZip)

	for _, u := range []string{filePathToURI(zipPath), filePathToURI(symZip)} {
		wcRec := httptest.NewRecorder()
		p.HandleWeChatChatArchive(wcRec, reqWithDeny(http.MethodGet, "/api/v1/files/wechat-chat?uri="+u, ""))
		if wcRec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for HandleWeChatChatArchive(%s), got %d", u, wcRec.Code)
		}
		zeRec := httptest.NewRecorder()
		p.HandleZipEntry(zeRec, reqWithDeny(http.MethodGet, "/api/v1/files/zip-entry?uri="+u+"&entry=msg.txt", ""))
		if zeRec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for HandleZipEntry(%s), got %d", u, zeRec.Code)
		}
	}

	// 8. HandleCreateLocalDir & HandleCloneGitHubRepo reject targets under denied dir.
	mkRec := httptest.NewRecorder()
	p.HandleCreateLocalDir(mkRec, reqWithDeny(http.MethodPost, "/gateway/fs/mkdir",
		`{"parentPath":"`+filepath.ToSlash(deniedSubdir)+`","name":"sub"}`))
	if mkRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on HandleCreateLocalDir under denied dir, got %d (%s)", mkRec.Code, mkRec.Body.String())
	}

	clRec := httptest.NewRecorder()
	p.HandleCloneGitHubRepo(clRec, reqWithDeny(http.MethodPost, "/gateway/projects/clone",
		`{"repoSlug":"octocat/hello","parentDir":"`+filepath.ToSlash(deniedSubdir)+`","async":true}`))
	if clRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on HandleCloneGitHubRepo into denied dir, got %d (%s)", clRec.Code, clRec.Body.String())
	}
}
