package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func resetTestState(t *testing.T) {
	t.Helper()
	cacheMu.Lock()
	cache = map[string]*cacheEnt{}
	cacheMu.Unlock()

	registryMu.Lock()
	registry = map[string]*repoStat{}
	registryDirty = false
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

	// main: c0 <- c1(squash #5) <- m1(merge PR #6 from feat/a, feat/a merged sub-branch sub1)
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

	// 验证奇数行从右到左连线的控制点方向正确
	a := &node{x: 1000, y: 300, rowMainY: 300}
	b := &node{x: 800, y: 446, rowMainY: 300}
	d := bezier(a, b)
	// 控制点1应向左 (1000 - 100 = 900)，控制点2应向右 (800 + 100 = 900)
	if d != "M 1000 300 C 900 300, 900 446, 800 446" {
		t.Fatalf("unexpected odd-row bezier path: %s", d)
	}
}

func TestGraphHandlerValidationAndHealthz(t *testing.T) {
	resetTestState(t)

	// /healthz
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	healthHandler(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ok"`) {
		t.Fatalf("unexpected /healthz response: %d %s", rec.Code, rec.Body.String())
	}

	// 非法路径 / 参数校验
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

	// ALLOWED_OWNERS 限制
	t.Setenv("ALLOWED_OWNERS", "mindnext-ai")
	r := httptest.NewRequest(http.MethodGet, "/graph/other-org/repo.svg", nil)
	w := httptest.NewRecorder()
	graphHandler(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed owner, got %d", w.Code)
	}
}

func TestSingleflightETagAndStaleFallback(t *testing.T) {
	resetTestState(t)

	var commitsHits atomic.Int32
	var failMode atomic.Bool
	var return304 atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/org/demo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"default_branch":"main"}`))
		case r.URL.Path == "/repos/org/demo/commits":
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

	// 1. 并发 10 个请求只应触发 1 次上游 commits 拉取
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodGet, "/graph/org/demo.svg", nil)
			w := httptest.NewRecorder()
			graphHandler(w, r)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<svg ") {
				t.Errorf("unexpected response: %d", w.Code)
			}
		}()
	}
	wg.Wait()
	if got := commitsHits.Load(); got != 1 {
		t.Fatalf("expected 1 upstream commits fetch via singleflight, got %d", got)
	}

	// 2. 使缓存过期，验证 ETag 304 续期
	cacheMu.Lock()
	cache["org/demo"].fetchedAt = time.Now().Add(-cacheTTL - time.Minute)
	cacheMu.Unlock()
	return304.Store(true)

	r304 := httptest.NewRequest(http.MethodGet, "/graph/org/demo.svg?theme=dark", nil)
	w304 := httptest.NewRecorder()
	graphHandler(w304, r304)
	if w304.Code != http.StatusOK || !strings.Contains(w304.Body.String(), "#0F172A") {
		t.Fatalf("expected 200 dark SVG on ETag 304 renewal, got %d", w304.Code)
	}
	if got := commitsHits.Load(); got != 1 {
		t.Fatalf("expected no extra full commit fetch on 304, got %d", got)
	}

	// 3. 使缓存再次过期且上游 403 限流，应回退旧缓存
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

	// 4. 不存在的仓库返回 404
	r404 := httptest.NewRequest(http.MethodGet, "/graph/org/missing.svg", nil)
	w404 := httptest.NewRecorder()
	graphHandler(w404, r404)
	if w404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing repo, got %d", w404.Code)
	}
}

func TestCacheEviction(t *testing.T) {
	resetTestState(t)
	cacheMu.Lock()
	defer cacheMu.Unlock()

	now := time.Now()
	for i := 0; i < maxCacheEntries; i++ {
		k := fmt.Sprintf("org/repo-%d", i)
		cache[k] = &cacheEnt{
			lastAccess: now.Add(time.Duration(i) * time.Second),
		}
	}
	evictOldestCacheLocked()
	if len(cache) != maxCacheEntries-1 {
		t.Fatalf("expected %d entries after eviction, got %d", maxCacheEntries-1, len(cache))
	}
	if _, exists := cache["org/repo-0"]; exists {
		t.Fatalf("expected oldest entry org/repo-0 to be evicted")
	}
}
