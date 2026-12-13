package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func resetTestState(t *testing.T) {
	t.Helper()
	t.Setenv("GRAPH_FIXTURE", "")
	t.Setenv("ALLOW_PRIVATE_REPOS", "")
	t.Setenv("ALLOWED_OWNERS", "")

	cacheMu.Lock()
	cache = map[string]*cacheEnt{}
	totalCacheBytes = 0
	cacheMu.Unlock()

	registryMu.Lock()
	registry = map[string]*repoStat{}
	registryDirty = false
	registryGen = 0
	registryPath = filepath.Join(t.TempDir(), "repos.json")
	registryMu.Unlock()
}

func TestRegexes(t *testing.T) {
	m := prMergeRe.FindStringSubmatch("Merge pull request #10 from mindnext-ai/feat/viewer-subject-focus")
	if m == nil || m[1] != "10" || m[2] != "feat/viewer-subject-focus" {
		t.Fatalf("unexpected prMergeRe match: %#v", m)
	}

	bm := branchMergeRe.FindStringSubmatch("Merge branch 'release/v1.2' into feat/x")
	if bm == nil || bm[1] != "release/v1.2" {
		t.Fatalf("unexpected branchMergeRe match: %#v", bm)
	}

	sm := squashPRRe.FindStringSubmatch("feat: support dark mode (#42)")
	if sm == nil || sm[1] != "42" {
		t.Fatalf("unexpected squashPRRe match: %#v", sm)
	}
}

func TestBuildLayoutFromFixture(t *testing.T) {
	data, err := os.ReadFile("fixture_commits.json")
	if err != nil {
		t.Fatalf("read fixture_commits.json: %v", err)
	}
	var commits []ghCommit
	if err := json.Unmarshal(data, &commits); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}

	L := buildLayout(commits)
	if len(L.nodes) != len(commits) {
		t.Fatalf("expected %d nodes, got %d", len(commits), len(L.nodes))
	}
	if L.segs != 4 || L.merges != 4 {
		t.Fatalf("expected 4 segs and 4 PR merges, got segs=%d merges=%d", L.segs, L.merges)
	}

	foundFullBranch := false
	for _, lb := range L.labels {
		if lb.text == "feat/viewer-subject-focus" {
			foundFullBranch = true
			break
		}
	}
	if !foundFullBranch {
		t.Fatalf("expected full branch label feat/viewer-subject-focus, got %+v", L.labels)
	}

	foundDashed := false
	for _, e := range L.edges {
		if e.dashed {
			foundDashed = true
			break
		}
	}
	if !foundDashed {
		t.Fatalf("expected at least one dashed edge for branch merging main")
	}

	svgLight := renderSVG(L, "mindnext-ai", "spatial-recon", "light")
	if !strings.Contains(svgLight, "<svg ") || !strings.Contains(svgLight, "<title>") || !strings.Contains(svgLight, "#FBFAF6") {
		t.Fatalf("invalid light SVG output")
	}
	svgDark := renderSVG(L, "mindnext-ai", "spatial-recon", "dark")
	if !strings.Contains(svgDark, "#0F172A") {
		t.Fatalf("expected dark theme background in dark SVG")
	}
}

func TestEmptyCommitsAndShortSHA(t *testing.T) {
	emptyL := buildLayout(nil)
	if emptyL.w <= 0 || emptyL.h <= 0 {
		t.Fatalf("expected positive dimensions for empty layout, got %.0fx%.0f", emptyL.w, emptyL.h)
	}
	svg := renderSVG(emptyL, "owner", "empty-repo", "light")
	if !strings.Contains(svg, "暂无提交记录") {
		t.Fatalf("expected empty state message in SVG")
	}

	shortCommits := []ghCommit{
		{
			Sha: "abc",
		},
	}
	shortCommits[0].Commit.Message = "init"
	L := buildLayout(shortCommits)
	if len(L.nodes) != 1 || L.nodes[0].sub != "abc" {
		t.Fatalf("unexpected short SHA handling: %+v", L.nodes)
	}
}

func TestSubBranchAndSquashPR(t *testing.T) {
	mk := func(sha, msg string, parents ...string) ghCommit {
		c := ghCommit{Sha: sha}
		c.Commit.Message = msg
		for _, p := range parents {
			c.Parents = append(c.Parents, struct {
				Sha string `json:"sha"`
			}{Sha: p})
		}
		return c
	}

	commits := []ghCommit{
		mk("m111111", "Merge pull request #6 from org/feat/a", "c111111", "f222222"),
		mk("f222222", "Merge branch 'sub' into feat/a", "f111111", "s111111"),
		mk("s111111", "sub-branch commit", "f111111"),
		mk("f111111", "feat commit", "c111111"),
		mk("c111111", "docs: update readme (#5)", "c000000"),
		mk("c000000", "Initial commit"),
	}

	L := buildLayout(commits)
	if L.merges != 2 {
		t.Fatalf("expected 2 PRs (1 merge + 1 squash), got %d", L.merges)
	}
	subNode := L.bySha["s111111"]
	if subNode == nil || subNode.laneOff == 0 {
		t.Fatalf("expected sub-branch commit to stay off main lane, got %+v", subNode)
	}
	squashNode := L.bySha["c111111"]
	if squashNode == nil || !strings.HasPrefix(squashNode.sub, "PR #5") {
		t.Fatalf("expected squash commit subtitle to include PR #5, got %+v", squashNode)
	}
}

func TestWrappedModeAndOddRowBezier(t *testing.T) {
	var commits []ghCommit
	const total = 65
	for i := total - 1; i >= 0; i-- {
		c := ghCommit{Sha: fmt.Sprintf("%040x", i+1)}
		c.Commit.Message = fmt.Sprintf("commit #%d", i)
		if i > 0 {
			c.Parents = append(c.Parents, struct {
				Sha string `json:"sha"`
			}{Sha: fmt.Sprintf("%040x", i)})
		}
		commits = append(commits, c)
	}

	L := buildLayout(commits)
	if !L.wrapped || L.rows < 2 {
		t.Fatalf("expected wrapped mode with >=2 rows, got wrapped=%v rows=%d", L.wrapped, L.rows)
	}

	a := &node{x: 1000, y: 300, rowMainY: 300}
	b := &node{x: 800, y: 446, rowMainY: 300}
	d := bezier(a, b)
	if d != "M 1000 300 C 900 300, 900 446, 800 446" {
		t.Fatalf("unexpected odd-row bezier path: %s", d)
	}
}

func TestSanitizeXMLAndLabelWidth(t *testing.T) {
	c1 := ghCommit{Sha: "2222222222222222222222222222222222222222"}
	c1.Parents = append(c1.Parents, struct {
		Sha string `json:"sha"`
	}{Sha: "1111111111111111111111111111111111111111"})
	c1.Parents = append(c1.Parents, struct {
		Sha string `json:"sha"`
	}{Sha: "3333333333333333333333333333333333333333"})
	c1.Commit.Message = "Merge pull request #1 from org/feat/extremely-long-branch-name-that-extends-right\x00\x07"

	c2 := ghCommit{Sha: "3333333333333333333333333333333333333333"}
	c2.Parents = append(c2.Parents, struct {
		Sha string `json:"sha"`
	}{Sha: "1111111111111111111111111111111111111111"})
	c2.Commit.Message = "work\x00\x0b"

	c0 := ghCommit{Sha: "1111111111111111111111111111111111111111"}
	c0.Commit.Message = "init"

	L := buildLayout([]ghCommit{c1, c2, c0})
	svg := renderSVG(L, "org", "repo", "light")
	if strings.ContainsRune(svg, '\x00') || strings.ContainsRune(svg, '\x07') || strings.ContainsRune(svg, '\x0b') {
		t.Fatalf("SVG contains forbidden XML control characters")
	}
	for _, lb := range L.labels {
		half := (textW(lb.text, 12.5) + 20) / 2
		if lb.x+half > L.w {
			t.Fatalf("branch label exceeds SVG width: x=%.1f half=%.1f w=%.1f", lb.x, half, L.w)
		}
	}
}

func TestGraphHandlerValidationAndHealthz(t *testing.T) {
	resetTestState(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	healthHandler(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ok"`) {
		t.Fatalf("unexpected /healthz response: %d %s", rec.Code, rec.Body.String())
	}

	cases := []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodPost, "/graph/a/b.svg", http.StatusMethodNotAllowed},
		{http.MethodGet, "/graph/a/b", http.StatusNotFound},
		{http.MethodGet, "/graph/../b.svg", http.StatusBadRequest},
		{http.MethodGet, "/graph/owner/bad..repo.svg", http.StatusBadRequest},
		{http.MethodGet, "/graph/owner/bad$repo.svg", http.StatusBadRequest},
	}
	for _, tc := range cases {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		w := httptest.NewRecorder()
		graphHandler(w, r)
		if w.Code != tc.want {
			t.Fatalf("%s %s: expected %d, got %d", tc.method, tc.path, tc.want, w.Code)
		}
	}

	t.Setenv("ALLOWED_OWNERS", "mindnext-ai")
	r := httptest.NewRequest(http.MethodGet, "/graph/other-org/repo.svg", nil)
	w := httptest.NewRecorder()
	graphHandler(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed owner, got %d", w.Code)
	}
}

func TestSingleflightETagAndFallback(t *testing.T) {
	resetTestState(t)

	var commitsHits atomic.Int32
	var failMode atomic.Bool
	var return304 atomic.Bool
	var missingMode atomic.Bool
	var gateActive atomic.Bool
	gateReached := make(chan struct{}, 1)
	gateRelease := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/org/demo":
			if missingMode.Load() {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"m1"`)
			_, _ = w.Write([]byte(`{"default_branch":"main","private":false}`))
		case r.URL.Path == "/repos/org/demo/commits":
			if gateActive.Load() {
				select {
				case gateReached <- struct{}{}:
				default:
				}
				<-gateRelease
			}
			if failMode.Load() {
				http.Error(w, "rate limited", http.StatusForbidden)
				return
			}
			if return304.Load() && r.Header.Get("If-None-Match") == `"v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			commitsHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte(`[{"sha":"1111111222222333333444444555555666666777","parents":[],"commit":{"message":"init","author":{"date":"2026-12-13T00:00:00Z"}}}]`))
		case r.URL.Path == "/repos/org/missing":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origBase := ghBaseURL
	ghBaseURL = srv.URL
	defer func() { ghBaseURL = origBase }()

	// 1. 严格并发屏障：10 个混合 light/dark 请求并发阻塞，合并为 1 次上游拉取，且各自返回正确主题
	gateActive.Store(true)
	const nWorkers = 10
	var startWG, doneWG sync.WaitGroup
	startWG.Add(nWorkers)
	for i := 0; i < nWorkers; i++ {
		doneWG.Add(1)
		theme := "light"
		wantColor := "#FBFAF6"
		if i%2 == 1 {
			theme = "dark"
			wantColor = "#0F172A"
		}
		go func(th, want string) {
			defer doneWG.Done()
			startWG.Done()
			r := httptest.NewRequest(http.MethodGet, "/graph/org/demo.svg?theme="+th, nil)
			w := httptest.NewRecorder()
			graphHandler(w, r)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
				t.Errorf("theme=%s expected %s, got code=%d", th, want, w.Code)
			}
		}(theme, wantColor)
	}
	startWG.Wait()
	<-gateReached
	deadline := time.Now().Add(2 * time.Second)
	for fetchSF.Waiters("org/demo") < nWorkers-1 && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	if got := fetchSF.Waiters("org/demo"); got != nWorkers-1 {
		t.Fatalf("expected %d concurrent waiters in singleflight, got %d", nWorkers-1, got)
	}
	gateActive.Store(false)
	close(gateRelease)
	doneWG.Wait()

	if got := commitsHits.Load(); got != 1 {
		t.Fatalf("expected 1 upstream commits fetch via singleflight, got %d", got)
	}

	// 2. 使缓存过期，验证 ETag 304 真正续期了 fetchedAt
	oldTime := time.Now().Add(-cacheTTL - time.Minute)
	cacheMu.Lock()
	cache["org/demo"].fetchedAt = oldTime
	cacheMu.Unlock()
	return304.Store(true)

	r304 := httptest.NewRequest(http.MethodGet, "/graph/org/demo.svg?theme=dark", nil)
	w304 := httptest.NewRecorder()
	graphHandler(w304, r304)
	if w304.Code != http.StatusOK || !strings.Contains(w304.Body.String(), "#0F172A") {
		t.Fatalf("expected 200 dark SVG on ETag 304 renewal, got %d", w304.Code)
	}
	cacheMu.Lock()
	renewedAt := cache["org/demo"].fetchedAt
	cacheMu.Unlock()
	if !renewedAt.After(oldTime) {
		t.Fatalf("expected fetchedAt to advance on 304 renewal")
	}
	if got := commitsHits.Load(); got != 1 {
		t.Fatalf("expected no extra full commit fetch on 304, got %d", got)
	}

	// 3. 瞬时 403 限流时回退旧缓存
	return304.Store(false)
	failMode.Store(true)
	cacheMu.Lock()
	cache["org/demo"].fetchedAt = time.Now().Add(-cacheTTL - time.Minute)
	cacheMu.Unlock()

	rStale := httptest.NewRequest(http.MethodGet, "/graph/org/demo.svg", nil)
	wStale := httptest.NewRecorder()
	graphHandler(wStale, rStale)
	if wStale.Code != http.StatusOK || !strings.Contains(wStale.Body.String(), "<svg ") {
		t.Fatalf("expected stale fallback 200, got %d", wStale.Code)
	}

	// 4. 仓库被删除返回 404 时，不应再返回旧缓存，应直接返回 404 并清理缓存
	failMode.Store(false)
	missingMode.Store(true)
	cacheMu.Lock()
	cache["org/demo"].fetchedAt = time.Now().Add(-cacheTTL - time.Minute)
	cacheMu.Unlock()

	rDeleted := httptest.NewRequest(http.MethodGet, "/graph/org/demo.svg", nil)
	wDeleted := httptest.NewRecorder()
	graphHandler(wDeleted, rDeleted)
	if wDeleted.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for deleted repo even with stale cache, got %d", wDeleted.Code)
	}

	// 5. 未知仓库返回 404
	r404 := httptest.NewRequest(http.MethodGet, "/graph/org/missing.svg", nil)
	w404 := httptest.NewRecorder()
	graphHandler(w404, r404)
	if w404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing repo, got %d", w404.Code)
	}
}

func TestPrivateRepoAndBranchRename(t *testing.T) {
	resetTestState(t)

	branch := "main"
	isPrivate := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/org/priv":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"default_branch":%q,"private":%v}`, branch, isPrivate)
		case "/repos/org/priv/commits":
			sha := "1111111222222333333444444555555666666777"
			msg := "main-commit"
			if r.URL.Query().Get("sha") == "trunk" {
				sha = "9999999888888777777666666555555444444333"
				msg = "trunk-commit"
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `[{"sha":%q,"parents":[],"commit":{"message":%q,"author":{"date":"2026-12-13T00:00:00Z"}}}]`, sha, msg)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origBase := ghBaseURL
	ghBaseURL = srv.URL
	defer func() { ghBaseURL = origBase }()

	// 默认拒绝私有仓库
	rPriv := httptest.NewRequest(http.MethodGet, "/graph/org/priv.svg", nil)
	wPriv := httptest.NewRecorder()
	graphHandler(wPriv, rPriv)
	if wPriv.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for private repo by default, got %d", wPriv.Code)
	}

	// 仅开启 ALLOW_PRIVATE_REPOS=true 但未配置 ALLOWED_OWNERS 时仍拒绝私有仓库
	t.Setenv("ALLOW_PRIVATE_REPOS", "true")
	rNoOwner := httptest.NewRequest(http.MethodGet, "/graph/org/priv.svg", nil)
	wNoOwner := httptest.NewRecorder()
	graphHandler(wNoOwner, rNoOwner)
	if wNoOwner.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when ALLOWED_OWNERS is unset for private repo, got %d", wNoOwner.Code)
	}

	// 同时配置 ALLOWED_OWNERS 后放行，且不录入公开首页展厅；同时检测默认分支从 main 改为 trunk
	t.Setenv("ALLOWED_OWNERS", "org")
	r1 := httptest.NewRequest(http.MethodGet, "/graph/org/priv.svg", nil)
	w1 := httptest.NewRecorder()
	graphHandler(w1, r1)
	if w1.Code != http.StatusOK || !strings.Contains(w1.Body.String(), "main-commit") {
		t.Fatalf("expected main-commit on first fetch, got %d", w1.Code)
	}
	registryMu.Lock()
	_, leakedToRegistry := registry["org/priv"]
	registryMu.Unlock()
	if leakedToRegistry {
		t.Fatalf("private repository should not be registered on public homepage")
	}

	branch = "trunk"
	cacheMu.Lock()
	cache["org/priv"].fetchedAt = time.Now().Add(-cacheTTL - time.Minute)
	cacheMu.Unlock()

	r2 := httptest.NewRequest(http.MethodGet, "/graph/org/priv.svg", nil)
	w2 := httptest.NewRecorder()
	graphHandler(w2, r2)
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), "trunk-commit") {
		t.Fatalf("expected trunk-commit after default branch change, got %d", w2.Code)
	}
}

func TestCacheEviction(t *testing.T) {
	resetTestState(t)
	cacheMu.Lock()
	defer cacheMu.Unlock()

	now := time.Now()
	for i := 0; i < maxCacheEntries; i++ {
		k := fmt.Sprintf("org/repo-%d", i)
		putCacheEntryLocked(k, &cacheEnt{
			lastAccess: now.Add(time.Duration(i) * time.Second),
			sizeBytes:  100,
		})
	}
	putCacheEntryLocked("org/repo-new", &cacheEnt{
		lastAccess: now.Add(time.Hour),
		sizeBytes:  100,
	})
	if len(cache) != maxCacheEntries {
		t.Fatalf("expected %d entries after bounded insert, got %d", maxCacheEntries, len(cache))
	}
	if _, exists := cache["org/repo-0"]; exists {
		t.Fatalf("expected oldest entry org/repo-0 to be evicted")
	}

	// 超过 maxCacheBytes 的单条记录不得破坏总预算上限
	putCacheEntryLocked("org/oversize", &cacheEnt{
		lastAccess: now.Add(2 * time.Hour),
		sizeBytes:  maxCacheBytes + 1,
	})
	if _, exists := cache["org/oversize"]; exists {
		t.Fatalf("expected oversized cache entry to be rejected")
	}
	if totalCacheBytes > maxCacheBytes {
		t.Fatalf("totalCacheBytes %d exceeded maxCacheBytes %d", totalCacheBytes, maxCacheBytes)
	}
}

func TestRegistryResilienceAndRequestOrigin(t *testing.T) {
	resetTestState(t)

	// null 元素与大小写变体合并
	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	raw := fmt.Sprintf(`[null,{"owner":"Org","repo":"Demo","first_seen":%q,"last_seen":%q,"count":3},{"owner":"org","repo":"demo","first_seen":%q,"last_seen":%q,"count":4}]`,
		t2.Format(time.RFC3339), t2.Format(time.RFC3339),
		t1.Format(time.RFC3339), t1.Format(time.RFC3339))
	if err := os.WriteFile(registryPath, []byte(raw), 0o644); err != nil {
		t.Fatalf("write fixture registry: %v", err)
	}
	loadRegistry()

	registryMu.Lock()
	got := registry["org/demo"]
	registryMu.Unlock()
	if got == nil || got.Count != 7 || !got.FirstSeen.Equal(t1) || !got.LastSeen.Equal(t2) {
		t.Fatalf("unexpected merged registry entry: %+v", got)
	}

	// flushRegistry 失败时不丢失 dirty 标记
	registryMu.Lock()
	badDir := t.TempDir()
	registryPath = badDir // 目标是目录，WriteFile(".tmp") 或 Rename 必失败
	registryDirty = true
	registryGen++
	registryMu.Unlock()

	flushRegistry()
	registryMu.Lock()
	stillDirty := registryDirty
	registryMu.Unlock()
	if !stillDirty {
		t.Fatalf("expected registryDirty to remain true when flush fails")
	}

	// requestOrigin 优先使用 X-Forwarded-Host 与 X-Forwarded-Proto
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "graph.mindnext.cn, internal")
	if origin := requestOrigin(req); origin != "https://graph.mindnext.cn" {
		t.Fatalf("unexpected origin: %s", origin)
	}
}
