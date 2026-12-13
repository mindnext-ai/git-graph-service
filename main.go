// git-graph-service: 把 GitHub 仓库的分支与合并历史实时生成一张全景 SVG。
// 用法: /graph/{owner}/{repo}.svg  —— 嵌进 README 后，每次有人打开仓库主页都会拉到最新图。
// 环境变量: PORT(默认 8090)、ADDR(默认 127.0.0.1)、GITHUB_TOKEN(提升配额或访问私有仓)、
// ALLOW_PRIVATE_REPOS(默认 false，设为 true 允许通过服务令牌访问私有仓)、
// GRAPH_FIXTURE(本地测试用提交 JSON)、GRAPH_REGISTRY(已接入仓库持久化 JSON 路径)、
// ALLOWED_OWNERS(可选，逗号分隔的允许访问 owner 白名单)、GRAPH_PUBLIC_REGISTER(默认 true，是否自动登记公开仓库到首页)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// ---------- 配置与常量 ----------

const (
	cacheTTL        = 10 * time.Minute
	maxCacheEntries = 256
	maxCacheBytes   = 32 * 1024 * 1024 // 32 MiB 缓存总预算，防大仓库耗尽内存
	maxRegistrySize = 500
	maxCommitPages  = 15
	fetchTimeout    = 45 * time.Second
)

var (
	validGHNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	prMergeRe     = regexp.MustCompile(`^Merge pull request #(\d+) from [^/]+/(\S+)`)
	branchMergeRe = regexp.MustCompile(`^Merge branch '([^']+)'`)
	squashPRRe    = regexp.MustCompile(`\s\(#(\d+)\)$`)

	errRepoNotFound  = errors.New("repository not found")
	errPrivateRepo   = errors.New("private repository access denied")
	errNotModified   = errors.New("not modified")
	errInvalidRepoID = errors.New("invalid owner or repository name")
)

var ghClient = &http.Client{
	Timeout: 15 * time.Second,
}

func allowedOwnersSet() map[string]bool {
	raw := strings.TrimSpace(os.Getenv("ALLOWED_OWNERS"))
	if raw == "" {
		return nil
	}
	set := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		if p := strings.ToLower(strings.TrimSpace(part)); p != "" {
			set[p] = true
		}
	}
	return set
}

func publicRegisterEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("GRAPH_PUBLIC_REGISTER")))
	return v != "false" && v != "0" && v != "no"
}

func allowPrivateRepos() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("ALLOW_PRIVATE_REPOS")))
	return v == "true" || v == "1" || v == "yes"
}

func validateRepoParam(s string) bool {
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") {
		return false
	}
	return validGHNameRe.MatchString(s)
}

// ---------- GitHub API ----------

type ghCommit struct {
	Sha     string `json:"sha"`
	Parents []struct {
		Sha string `json:"sha"`
	} `json:"parents"`
	Commit struct {
		Message string `json:"message"`
		Author  struct {
			Date string `json:"date"`
		} `json:"author"`
	} `json:"commit"`
}

type ghRepo struct {
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
}

var ghBaseURL = "https://api.github.com"

func ghGet(ctx context.Context, reqURL, ifNoneMatch string, out interface{}) (etag string, err error) {
	req, err := http.NewRequestWithContext(ctx, "GET", reqURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "git-graph-service")
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	if tok := os.Getenv("GITHUB_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := ghClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if rem := resp.Header.Get("X-RateLimit-Remaining"); rem != "" {
		if n, convErr := strconv.Atoi(rem); convErr == nil && n <= 20 {
			log.Printf("github rate limit low: remaining=%d reset=%s url=%s",
				n, resp.Header.Get("X-RateLimit-Reset"), reqURL)
		}
	}

	if resp.StatusCode == http.StatusNotModified {
		return ifNoneMatch, errNotModified
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", errRepoNotFound
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return "", fmt.Errorf("github %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16*1024*1024)).Decode(out); err != nil {
		return "", err
	}
	return resp.Header.Get("ETag"), nil
}

type fetchResult struct {
	commits       []ghCommit
	defaultBranch string
	isPrivate     bool
	metaETag      string
	commitsETag   string
	notModified   bool
}

func privateRepoAllowed(owner string) bool {
	if !allowPrivateRepos() {
		return false
	}
	owners := allowedOwnersSet()
	return owners != nil && owners[strings.ToLower(owner)]
}

func fetchCommitsConditional(ctx context.Context, owner, repo, cachedBranch string, cachedPrivate bool, cachedMetaETag, cachedCommitsETag string) (*fetchResult, error) {
	if fx := os.Getenv("GRAPH_FIXTURE"); fx != "" {
		data, err := os.ReadFile(fx)
		if err != nil {
			return nil, err
		}
		var commits []ghCommit
		if err := json.Unmarshal(data, &commits); err != nil {
			return nil, err
		}
		return &fetchResult{commits: commits, defaultBranch: "main"}, nil
	}

	escOwner := url.PathEscape(owner)
	escRepo := url.PathEscape(repo)

	// 每次刷新用条件请求检查仓库元数据：可零配额感知默认分支改名或私有化变更
	branch := cachedBranch
	isPrivate := cachedPrivate
	metaETag := cachedMetaETag
	var meta ghRepo
	metaURL := fmt.Sprintf("%s/repos/%s/%s", ghBaseURL, escOwner, escRepo)
	newMetaETag, metaErr := ghGet(ctx, metaURL, cachedMetaETag, &meta)
	switch {
	case metaErr == nil:
		isPrivate = meta.Private
		if isPrivate && !privateRepoAllowed(owner) {
			return nil, errPrivateRepo
		}
		metaETag = newMetaETag
		newBranch := meta.DefaultBranch
		if newBranch == "" {
			newBranch = "main"
		}
		if newBranch != branch {
			// 默认分支变化时清空 commits ETag，强制拉取新分支提交
			cachedCommitsETag = ""
			branch = newBranch
		}
	case errors.Is(metaErr, errNotModified) && branch != "":
		if isPrivate && !privateRepoAllowed(owner) {
			return nil, errPrivateRepo
		}
		// 元数据未变，沿用 cachedBranch、isPrivate 与 metaETag
	default:
		return nil, metaErr
	}

	var all []ghCommit
	var page1ETag string
	for page := 1; page <= maxCommitPages; page++ {
		var batch []ghCommit
		reqURL := fmt.Sprintf("%s/repos/%s/%s/commits?sha=%s&per_page=100&page=%d",
			ghBaseURL, escOwner, escRepo, url.QueryEscape(branch), page)
		inm := ""
		if page == 1 {
			inm = cachedCommitsETag
		}
		etag, err := ghGet(ctx, reqURL, inm, &batch)
		if err != nil {
			if errors.Is(err, errNotModified) && page == 1 {
				return &fetchResult{
					defaultBranch: branch,
					isPrivate:     isPrivate,
					metaETag:      metaETag,
					commitsETag:   cachedCommitsETag,
					notModified:   true,
				}, nil
			}
			return nil, err
		}
		for i := range batch {
			// 仅保留首行截断内容用于排版与悬浮提示，防止超大提交说明耗尽内存
			batch[i].Commit.Message = truncRunes(firstLine(batch[i].Commit.Message), 200)
		}
		if page == 1 {
			page1ETag = etag
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			break
		}
	}
	return &fetchResult{
		commits:       all,
		defaultBranch: branch,
		isPrivate:     isPrivate,
		metaETag:      metaETag,
		commitsETag:   page1ETag,
	}, nil
}

// ---------- Singleflight（并发请求合并，防缓存击穿） ----------

type sfCall struct {
	wg      sync.WaitGroup
	waiters int
	val     interface{}
	err     error
}

type sfGroup struct {
	mu sync.Mutex
	m  map[string]*sfCall
}

func (g *sfGroup) Waiters(key string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c, ok := g.m[key]; ok {
		return c.waiters
	}
	return 0
}

func (g *sfGroup) Do(key string, fn func() (interface{}, error)) (interface{}, error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*sfCall)
	}
	if c, ok := g.m[key]; ok {
		c.waiters++
		g.mu.Unlock()
		c.wg.Wait()
		return c.val, c.err
	}
	c := new(sfCall)
	c.wg.Add(1)
	g.m[key] = c
	g.mu.Unlock()

	c.val, c.err = fn()
	c.wg.Done()

	g.mu.Lock()
	delete(g.m, key)
	g.mu.Unlock()

	return c.val, c.err
}

var fetchSF sfGroup

// ---------- 布局 ----------

const (
	colMain  = "#2563EB"
	laneGap  = 150.0
	colStart = 95.0
	colStep  = 186.0
)

var palette = []string{"#7C3AED", "#059669", "#D97706", "#DB2777", "#0891B2", "#9333EA", "#65A30D"}

type node struct {
	sha, title, sub, kind string // kind: root/normal/merge/head
	fullMsg, date         string
	x, y                  float64
	color                 string
	layer                 int
	col                   int     // 排版列：分支提交按「距合并点几步」右对齐到合并点前，缺省等于 layer
	laneOff               float64 // 泳道偏移（单位：条泳道；0=主干，负=上方，正=下方）
	rowMainY              float64 // 本行主干的 y（换行模式下每行不同）
}

type edge struct {
	from, to *node
	color    string
	dashed   bool
}

type branchLabel struct {
	x, y    float64
	color   string
	text    string
	layerF  float64 // 逻辑横坐标（列，可为小数）：finalize 时换算成像素
	laneOff float64
	side    int
}

type layout struct {
	nodes     []*node
	bySha     map[string]*node
	edges     []edge
	labels    []branchLabel
	w, h      float64
	mainY     float64
	merges    int
	segs      int
	wrapped   bool // 思维导图换行模式（大仓库）
	rows      int
	rowH      float64
	rowMainY0 float64
}

func sanitizeXMLText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return r
		}
		if r < 0x20 || r == 0x7F || (r >= 0xD800 && r <= 0xDFFF) || r == 0xFFFE || r == 0xFFFF {
			return -1
		}
		return r
	}, s)
}

func firstLine(msg string) string {
	if i := strings.Index(msg, "\n"); i >= 0 {
		msg = msg[:i]
	}
	return sanitizeXMLText(strings.TrimSpace(msg))
}

func truncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

func shortSHA(sha string) string {
	if len(sha) <= 7 {
		return sha
	}
	return sha[:7]
}

func buildLayout(commits []ghCommit) *layout {
	bySha := map[string]*ghCommit{}
	for i := range commits {
		c := &commits[i]
		bySha[c.Sha] = c
	}
	if len(commits) == 0 {
		return &layout{
			bySha: map[string]*node{},
			w:     640,
			h:     200,
			mainY: 128,
		}
	}
	head := commits[0].Sha

	// 主干：从 HEAD 沿第一父回溯（加 visited 防畸形环）
	mainSet := map[string]bool{}
	var mainChron []string
	for cur := head; ; {
		if mainSet[cur] {
			break
		}
		mainSet[cur] = true
		mainChron = append(mainChron, cur)
		c := bySha[cur]
		if c == nil || len(c.Parents) == 0 {
			break
		}
		next := c.Parents[0].Sha
		if _, ok := bySha[next]; !ok {
			break
		}
		cur = next
	}
	for i, j := 0, len(mainChron)-1; i < j; i, j = i+1, j-1 {
		mainChron[i], mainChron[j] = mainChron[j], mainChron[i]
	}

	// layer：到根的最长路径（决定列），visiting 防止畸形环导致无限递归
	layerMemo := map[string]int{}
	visiting := map[string]bool{}
	var layerOf func(sha string, depth int) int
	layerOf = func(sha string, depth int) int {
		if v, ok := layerMemo[sha]; ok {
			return v
		}
		if depth > 2500 || visiting[sha] {
			return 0
		}
		c := bySha[sha]
		if c == nil {
			return -1
		}
		visiting[sha] = true
		max := -1
		for _, p := range c.Parents {
			if _, ok := bySha[p.Sha]; ok {
				if l := layerOf(p.Sha, depth+1); l > max {
					max = l
				}
			}
		}
		delete(visiting, sha)
		layerMemo[sha] = max + 1
		return max + 1
	}

	type segment struct {
		commits []string // 从分支头到分叉点（新→旧）
		fork    string
		merge   string
		branch  string
		pr      string
		color   string
		side    int // -1 上 / +1 下
		lane    int
	}
	var segs []*segment
	segOf := map[string]*segment{}
	prMerges := 0

	for _, m := range mainChron {
		c := bySha[m]
		if len(c.Parents) < 2 {
			if squashPRRe.MatchString(firstLine(c.Commit.Message)) {
				prMerges++
			}
			continue
		}
		second := c.Parents[1].Sha
		if _, ok := bySha[second]; !ok {
			continue
		}
		seg := &segment{merge: m}
		cur := second
		for {
			if mainSet[cur] {
				seg.fork = cur
				break
			}
			if _, owned := segOf[cur]; owned {
				// 共享祖先已在更早分支中归档，停止回溯避免覆盖其归属
				seg.fork = cur
				break
			}
			cc := bySha[cur]
			if cc == nil {
				break
			}
			seg.commits = append(seg.commits, cur)
			segOf[cur] = seg
			if len(cc.Parents) == 0 {
				break
			}
			cur = cc.Parents[0].Sha
		}
		// 吸收该分支内部二次分叉/子分支合入的祖先提交，避免其落到主干泳道
		queue := append([]string(nil), seg.commits...)
		for len(queue) > 0 {
			sha := queue[0]
			queue = queue[1:]
			cc := bySha[sha]
			if cc == nil {
				continue
			}
			for _, p := range cc.Parents {
				if mainSet[p.Sha] || segOf[p.Sha] != nil || bySha[p.Sha] == nil {
					continue
				}
				segOf[p.Sha] = seg
				queue = append(queue, p.Sha)
			}
		}
		if m2 := prMergeRe.FindStringSubmatch(firstLine(c.Commit.Message)); m2 != nil {
			seg.pr = m2[1]
			seg.branch = m2[2]
			prMerges++
		} else if m2 := branchMergeRe.FindStringSubmatch(firstLine(c.Commit.Message)); m2 != nil {
			seg.branch = m2[1]
		}
		segs = append(segs, seg)
	}

	// 泳道分配：按合并先后交替上下；同侧用区间装箱——列区间不重叠的分支共用一条泳道
	for i, seg := range segs {
		seg.color = palette[i%len(palette)]
		if i%2 == 0 {
			seg.side = -1
		} else {
			seg.side = 1
		}
	}
	type span struct{ lo, hi int }
	laneSpans := map[int]map[int][]span{} // side -> lane -> spans
	for _, seg := range segs {
		lo, hi := layerOf(seg.fork, 0), layerOf(seg.merge, 0)
		if seg.fork == "" && len(seg.commits) > 0 {
			// 独立根合入（无分叉点）：以该段最旧提交的列作为左界
			lo = layerOf(seg.commits[len(seg.commits)-1], 0)
		}
		if lo < 0 {
			lo = 0
		}
		if laneSpans[seg.side] == nil {
			laneSpans[seg.side] = map[int][]span{}
		}
		lane := 0
		for {
			overlap := false
			for _, sp := range laneSpans[seg.side][lane] {
				if lo < sp.hi && sp.lo < hi {
					overlap = true
					break
				}
			}
			if !overlap {
				break
			}
			lane++
		}
		seg.lane = lane
		laneSpans[seg.side][lane] = append(laneSpans[seg.side][lane], span{lo, hi})
	}
	upCount, downCount := 0, 0
	for _, seg := range segs {
		if seg.side < 0 && seg.lane+1 > upCount {
			upCount = seg.lane + 1
		}
		if seg.side > 0 && seg.lane+1 > downCount {
			downCount = seg.lane + 1
		}
	}

	L := &layout{bySha: map[string]*node{}, merges: prMerges, segs: len(segs)}

	for sha, c := range bySha {
		msg := firstLine(c.Commit.Message)
		n := &node{
			sha:     sha,
			color:   colMain,
			layer:   layerOf(sha, 0),
			sub:     shortSHA(sha),
			fullMsg: truncRunes(msg, 200),
			date:    sanitizeXMLText(c.Commit.Author.Date),
		}
		n.col = n.layer
		if seg, ok := segOf[sha]; ok {
			n.color = seg.color
			n.laneOff = float64(seg.side) * float64(seg.lane+1)
		}
		switch {
		case sha == head:
			n.kind = "head"
		case len(c.Parents) >= 2:
			n.kind = "merge"
		case len(c.Parents) == 0:
			n.kind = "root"
		default:
			n.kind = "normal"
		}
		if mainSet[sha] {
			if m2 := prMergeRe.FindStringSubmatch(msg); m2 != nil {
				n.title = "合并 PR #" + m2[1]
				n.sub = truncRunes(m2[2], 18)
			} else if sm := squashPRRe.FindStringSubmatch(msg); sm != nil && len(c.Parents) < 2 {
				cleanMsg := strings.TrimSuffix(msg, sm[0])
				n.title = truncRunes(cleanMsg, 11)
				n.sub = "PR #" + sm[1] + " · " + shortSHA(sha)
			} else {
				n.title = truncRunes(msg, 11)
			}
		} else if bm := branchMergeRe.FindStringSubmatch(msg); bm != nil {
			n.title = truncRunes("合入 "+bm[1], 11)
		} else {
			n.title = truncRunes(msg, 11)
		}
		L.nodes = append(L.nodes, n)
		L.bySha[sha] = n
	}
	sort.Slice(L.nodes, func(i, j int) bool { return L.nodes[i].layer < L.nodes[j].layer })

	// 边：父（左）→ 子（右）
	for sha, c := range bySha {
		child := L.bySha[sha]
		for pi, p := range c.Parents {
			parent, ok := L.bySha[p.Sha]
			if !ok {
				continue
			}
			e := edge{from: parent, to: child}
			switch {
			case segOf[sha] != nil && pi == 0:
				e.color = segOf[sha].color // 分支内部与分叉边
			case segOf[p.Sha] != nil:
				e.color = segOf[p.Sha].color // 分支头并入主干（或子分支合入）的合并边
			case segOf[sha] != nil && mainSet[p.Sha]:
				e.color = colMain // 分支侧合入主干（虚线）
				e.dashed = true
			default:
				e.color = colMain
			}
			L.edges = append(L.edges, e)
		}
	}

	// 分支提交右对齐：按距合并点的步数排到合并点前，而不是按被拉长的 layer 排。
	for _, seg := range segs {
		ml := layerOf(seg.merge, 0)
		for i, sha := range seg.commits {
			if segOf[sha] != seg {
				continue
			}
			if n, ok := L.bySha[sha]; ok {
				col := ml - 1 - i
				if col < 0 {
					col = 0
				}
				n.col = col
			}
		}
	}

	// 分支标签先存逻辑坐标（列 + 泳道），finalize 时统一换算成像素
	for _, seg := range segs {
		if seg.branch == "" {
			continue
		}
		lo := layerOf(seg.fork, 0)
		if fn, ok := L.bySha[seg.fork]; ok && fn != nil {
			lo = fn.col
		}
		if seg.fork == "" && len(seg.commits) > 0 {
			if tn, ok := L.bySha[seg.commits[len(seg.commits)-1]]; ok && tn != nil {
				lo = tn.col
			}
		}
		if lo < 0 {
			lo = 0
		}
		hi := layerOf(seg.merge, 0)
		if mn, ok := L.bySha[seg.merge]; ok && mn != nil {
			hi = mn.col
		}
		L.labels = append(L.labels, branchLabel{
			layerF:  (float64(lo) + float64(hi)) / 2,
			laneOff: float64(seg.side) * float64(seg.lane+1),
			side:    seg.side, color: seg.color, text: truncRunes(seg.branch, 28),
		})
	}

	maxCol := 0
	for _, n := range L.nodes {
		if n.col > maxCol {
			maxCol = n.col
		}
	}
	finalizeLayout(L, maxCol, upCount, downCount)
	return L
}

// finalizeLayout 把逻辑坐标（列 layer + 泳道 laneOff）落成像素坐标。
// 小仓库单行横排；列数超过阈值的大仓库切换思维导图模式：主干蛇形换行，
// 每行容纳 wrapCols 列，分支就近挂在所在行主干的上下方。
const (
	wrapThreshold = 48
	wrapCols      = 40
	wrapStep      = 176.0
	wrapGap       = 146.0
)

func finalizeLayout(L *layout, maxCol, upCount, downCount int) {
	cols := maxCol + 1
	if cols <= wrapThreshold {
		mainY := 108.0 + float64(upCount)*laneGap + 56
		L.mainY = mainY
		L.w = colStart + float64(maxCol)*colStep + 120
		L.h = mainY + float64(downCount)*laneGap + 124
		for _, n := range L.nodes {
			n.x = colStart + float64(n.col)*colStep
			n.y = mainY + n.laneOff*laneGap
			n.rowMainY = mainY
		}
		for i := range L.labels {
			lb := &L.labels[i]
			wpx := textW(lb.text, 12.5) + 20
			lb.x = math.Max(colStart+lb.layerF*colStep, wpx/2+12)
			if right := lb.x + wpx/2 + 16; right > L.w {
				L.w = right
			}
			y := mainY + lb.laneOff*laneGap
			if lb.side > 0 {
				lb.y = y + 58
			} else {
				lb.y = y - 46
			}
		}
		return
	}

	L.wrapped = true
	L.rows = (cols + wrapCols - 1) / wrapCols
	L.rowH = float64(upCount+downCount)*wrapGap + 225
	L.w = colStart + float64(wrapCols-1)*wrapStep + 140
	L.h = 108 + float64(L.rows)*L.rowH + 36
	rowMainY := func(r int) float64 {
		return 108 + float64(r)*L.rowH + float64(upCount)*wrapGap + 68
	}
	L.rowMainY0 = rowMainY(0)
	L.mainY = L.rowMainY0
	pos := func(layerF float64) (float64, int) {
		r := int(layerF) / wrapCols
		k := layerF - float64(r*wrapCols)
		if r%2 == 1 {
			k = float64(wrapCols-1) - k
		}
		return colStart + k*wrapStep, r
	}
	for _, n := range L.nodes {
		x, r := pos(float64(n.col))
		n.x = x
		n.rowMainY = rowMainY(r)
		n.y = n.rowMainY + n.laneOff*wrapGap
	}
	for i := range L.labels {
		lb := &L.labels[i]
		x, r := pos(lb.layerF)
		wpx := textW(lb.text, 12.5) + 20
		lb.x = math.Max(x, wpx/2+12)
		if right := lb.x + wpx/2 + 16; right > L.w {
			L.w = right
		}
		y := rowMainY(r) + lb.laneOff*wrapGap
		if lb.side > 0 {
			lb.y = y + 54
		} else {
			lb.y = y - 44
		}
	}
}

// ---------- SVG 渲染 ----------

func textW(s string, px float64) float64 {
	w := 0.0
	for _, r := range s {
		if r > 0x2E7F {
			w += px
		} else {
			w += px * 0.56
		}
	}
	return w
}

func bezier(a, b *node) string {
	// 同行（含单行模式）：区分从左到右（偶数行）和从右到左（奇数行）
	if math.Abs(a.rowMainY-b.rowMainY) < 0.5 {
		if a.y == b.y {
			return fmt.Sprintf("M %.0f %.0f L %.0f %.0f", a.x, a.y, b.x, b.y)
		}
		dx := math.Max(40, math.Abs(b.x-a.x)*0.5)
		if b.x >= a.x {
			return fmt.Sprintf("M %.0f %.0f C %.0f %.0f, %.0f %.0f, %.0f %.0f",
				a.x, a.y, a.x+dx, a.y, b.x-dx, b.y, b.x, b.y)
		}
		return fmt.Sprintf("M %.0f %.0f C %.0f %.0f, %.0f %.0f, %.0f %.0f",
			a.x, a.y, a.x-dx, a.y, b.x+dx, b.y, b.x, b.y)
	}
	// 跨行 U 形转弯（蛇形折行边界，x 几乎相等）
	if math.Abs(b.x-a.x) < 1.0 {
		turn := -34.0
		if a.x > colStart+float64(wrapCols-1)*wrapStep*0.5 {
			turn = 46.0
		}
		return fmt.Sprintf("M %.0f %.0f C %.0f %.0f, %.0f %.0f, %.0f %.0f",
			a.x, a.y, a.x+turn, a.y, b.x+turn, b.y, b.x, b.y)
	}
	// 跨行连接：使用垂直方向控制点，平滑过渡到下一行
	dy := (b.y - a.y) * 0.5
	return fmt.Sprintf("M %.0f %.0f C %.0f %.0f, %.0f %.0f, %.0f %.0f",
		a.x, a.y, a.x, a.y+dy, b.x, b.y-dy, b.x, b.y)
}

type svgPalette struct {
	bg, dot, title, sub, date, cardFill, cardStroke, cardTitle, cardSub, nodeCenter string
}

func themePalette(theme string) svgPalette {
	if theme == "dark" {
		return svgPalette{
			bg:         "#0F172A",
			dot:        "#1E293B",
			title:      "#F1F5F9",
			sub:        "#94A3B8",
			date:       "#64748B",
			cardFill:   "#1E293B",
			cardStroke: "#334155",
			cardTitle:  "#E2E8F0",
			cardSub:    "#94A3B8",
			nodeCenter: "#0F172A",
		}
	}
	return svgPalette{
		bg:         "#FBFAF6",
		dot:        "#E4E0D4",
		title:      "#1F2937",
		sub:        "#6B7280",
		date:       "#9CA3AF",
		cardFill:   "#FFFFFF",
		cardStroke: "#E3E1D8",
		cardTitle:  "#374151",
		cardSub:    "#9CA3AF",
		nodeCenter: "#FFFFFF",
	}
}

func renderSVG(L *layout, owner, repo, theme string) string {
	var sb strings.Builder
	p := themePalette(theme)
	W, H := L.w, L.h
	fmt.Fprintf(&sb, `<svg xmlns="http://www.w3.org/2000/svg" width="%.0f" height="%.0f" viewBox="0 0 %.0f %.0f" font-family="-apple-system, 'PingFang SC', 'Hiragino Sans GB', 'Microsoft YaHei', 'Noto Sans CJK SC', sans-serif">`, W, H, W, H)
	fmt.Fprintf(&sb, `<rect width="%.0f" height="%.0f" rx="18" fill="%s"/>`, W, H, p.bg)
	if !L.wrapped {
		for gx := 30.0; gx < W-10; gx += 26 {
			for gy := 100.0; gy < H-16; gy += 26 {
				fmt.Fprintf(&sb, `<circle cx="%.0f" cy="%.0f" r="1.1" fill="%s"/>`, gx, gy, p.dot)
			}
		}
	}
	fmt.Fprintf(&sb, `<text x="36" y="46" font-size="25" font-weight="700" fill="%s">%s · 分支与合并全景</text>`, p.title, html.EscapeString(sanitizeXMLText(repo)))
	fmt.Fprintf(&sb, `<text x="36" y="74" font-size="13.5" fill="%s">%s/%s — %d 条分支、%d 次 PR 合并，数据实时来自 GitHub</text>`,
		p.sub, html.EscapeString(sanitizeXMLText(owner)), html.EscapeString(sanitizeXMLText(repo)), L.segs, L.merges)
	fmt.Fprintf(&sb, `<text x="%.0f" y="46" font-size="12" fill="%s" text-anchor="end">%s</text>`, W-36, p.date, time.Now().Format("2006-01-02"))

	if len(L.nodes) == 0 {
		fmt.Fprintf(&sb, `<text x="%.0f" y="%.0f" font-size="14" fill="%s" text-anchor="middle">暂无提交记录</text>`, W/2, H/2+20, p.sub)
		sb.WriteString(`</svg>`)
		return sb.String()
	}

	// main 标签：单行模式一个；换行模式每行一个
	mainTag := func(my float64) {
		fmt.Fprintf(&sb, `<rect x="36" y="%.0f" width="58" height="22" rx="11" fill="%s" opacity="0.14"/>`, my-34, colMain)
		fmt.Fprintf(&sb, `<text x="65" y="%.0f" font-size="12.5" font-weight="700" fill="%s" text-anchor="middle">main</text>`, my-19, colMain)
	}
	if L.wrapped {
		for r := 0; r < L.rows; r++ {
			mainTag(L.rowMainY0 + float64(r)*L.rowH)
		}
	} else {
		mainTag(L.mainY)
	}

	for _, e := range L.edges {
		dash := ""
		if e.dashed {
			dash = ` stroke-dasharray="6 5"`
		}
		fmt.Fprintf(&sb, `<path d="%s" fill="none" stroke="%s" stroke-width="3" stroke-linecap="round" opacity="0.8"%s/>`, bezier(e.from, e.to), e.color, dash)
	}
	for _, lb := range L.labels {
		wpx := textW(lb.text, 12.5) + 20
		fmt.Fprintf(&sb, `<rect x="%.0f" y="%.0f" width="%.0f" height="22" rx="11" fill="%s" opacity="0.14"/>`, lb.x-wpx/2, lb.y-15, wpx, lb.color)
		fmt.Fprintf(&sb, `<text x="%.0f" y="%.0f" font-size="12.5" font-weight="600" fill="%s" text-anchor="middle">%s</text>`, lb.x, lb.y, lb.color, html.EscapeString(sanitizeXMLText(lb.text)))
	}
	for _, n := range L.nodes {
		cw := math.Max(textW(n.title, 12.5), textW(n.sub, 10.5)) + 30
		if cw < 96 {
			cw = 96
		}
		ch := 40.0
		var cy float64
		if n.y > n.rowMainY {
			cy = n.y - 20 - ch
		} else {
			cy = n.y + 20
		}
		cx := math.Min(math.Max(n.x-cw/2, 8), W-cw-8)
		tip := n.fullMsg
		if n.date != "" {
			tip += "\n" + shortSHA(n.sha) + " · " + n.date
		} else {
			tip += "\n" + shortSHA(n.sha)
		}
		sb.WriteString(`<g>`)
		fmt.Fprintf(&sb, `<title>%s</title>`, html.EscapeString(sanitizeXMLText(tip)))
		fmt.Fprintf(&sb, `<rect x="%.0f" y="%.0f" width="%.0f" height="%.0f" rx="9" fill="%s" stroke="%s" stroke-width="1"/>`, cx, cy, cw, ch, p.cardFill, p.cardStroke)
		fmt.Fprintf(&sb, `<rect x="%.0f" y="%.0f" width="3.5" height="%.0f" rx="1.75" fill="%s"/>`, cx, cy+6, ch-12, n.color)
		fmt.Fprintf(&sb, `<text x="%.0f" y="%.0f" font-size="12.5" font-weight="600" fill="%s">%s</text>`, cx+13, cy+17, p.cardTitle, html.EscapeString(sanitizeXMLText(n.title)))
		fmt.Fprintf(&sb, `<text x="%.0f" y="%.0f" font-size="10.5" fill="%s">%s</text>`, cx+13, cy+33, p.cardSub, html.EscapeString(sanitizeXMLText(n.sub)))
		sb.WriteString(`</g>`)
	}
	for _, n := range L.nodes {
		sb.WriteString(`<g>`)
		fmt.Fprintf(&sb, `<title>%s (%s)</title>`, html.EscapeString(sanitizeXMLText(n.fullMsg)), html.EscapeString(shortSHA(n.sha)))
		switch n.kind {
		case "merge":
			fmt.Fprintf(&sb, `<circle cx="%.0f" cy="%.0f" r="12" fill="%s" stroke="%s" stroke-width="3.5"/><circle cx="%.0f" cy="%.0f" r="4" fill="%s"/>`, n.x, n.y, n.color, p.nodeCenter, n.x, n.y, p.nodeCenter)
		case "head":
			fmt.Fprintf(&sb, `<circle cx="%.0f" cy="%.0f" r="13" fill="%s" stroke="%s" stroke-width="3.5"/><circle cx="%.0f" cy="%.0f" r="4.5" fill="%s"/>`, n.x, n.y, n.color, p.nodeCenter, n.x, n.y, p.nodeCenter)
		case "root":
			fmt.Fprintf(&sb, `<circle cx="%.0f" cy="%.0f" r="11" fill="%s" stroke="%s" stroke-width="4"/>`, n.x, n.y, p.nodeCenter, n.color)
		default:
			fmt.Fprintf(&sb, `<circle cx="%.0f" cy="%.0f" r="9.5" fill="%s" stroke="%s" stroke-width="4"/>`, n.x, n.y, p.nodeCenter, n.color)
		}
		sb.WriteString(`</g>`)
	}
	sb.WriteString(`</svg>`)
	return sb.String()
}

// ---------- HTTP 与有界缓存 ----------

type cacheEnt struct {
	commits       []ghCommit
	defaultBranch string
	isPrivate     bool
	metaETag      string
	commitsETag   string
	fetchedAt     time.Time
	lastAccess    time.Time
	svgs          map[string]string
	sizeBytes     int
	owner         string
	repo          string
}

var (
	cacheMu         sync.Mutex
	cache           = map[string]*cacheEnt{}
	totalCacheBytes int
)

func estimateCommitsBytes(commits []ghCommit) int {
	n := len(commits) * 160
	for i := range commits {
		n += len(commits[i].Commit.Message) + len(commits[i].Parents)*48
	}
	return n
}

func deleteCacheKeyLocked(key string) {
	if old, ok := cache[key]; ok {
		totalCacheBytes -= old.sizeBytes
		if totalCacheBytes < 0 {
			totalCacheBytes = 0
		}
		delete(cache, key)
	}
}

func evictOldestExceptLocked(keepKey string) bool {
	var oldestKey string
	var oldestAt time.Time
	for k, v := range cache {
		if k == keepKey {
			continue
		}
		if oldestKey == "" || v.lastAccess.Before(oldestAt) {
			oldestKey = k
			oldestAt = v.lastAccess
		}
	}
	if oldestKey == "" {
		return false
	}
	deleteCacheKeyLocked(oldestKey)
	return true
}

func putCacheEntryLocked(key string, ent *cacheEnt) {
	deleteCacheKeyLocked(key)
	if ent.sizeBytes > maxCacheBytes {
		return
	}
	for len(cache) >= maxCacheEntries || (len(cache) > 0 && totalCacheBytes+ent.sizeBytes > maxCacheBytes) {
		if !evictOldestExceptLocked("") {
			break
		}
	}
	cache[key] = ent
	totalCacheBytes += ent.sizeBytes
}

func getOrRenderSVG(ent *cacheEnt, owner, repo, theme string) string {
	if svg, ok := ent.svgs[theme]; ok {
		return svg
	}
	svg := renderSVG(buildLayout(ent.commits), owner, repo, theme)
	key := strings.ToLower(owner + "/" + repo)
	cur, inCache := cache[key]
	if !inCache || cur != ent {
		return svg
	}
	if ent.sizeBytes+len(svg) > maxCacheBytes {
		deleteCacheKeyLocked(key)
		return svg
	}
	for totalCacheBytes+len(svg) > maxCacheBytes {
		if !evictOldestExceptLocked(key) {
			break
		}
	}
	if ent.svgs == nil {
		ent.svgs = make(map[string]string, 2)
	}
	ent.svgs[theme] = svg
	ent.sizeBytes += len(svg)
	totalCacheBytes += len(svg)
	return svg
}

func graphHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "graph" || !strings.HasSuffix(parts[2], ".svg") {
		http.NotFound(w, r)
		return
	}
	owner := parts[1]
	repo := strings.TrimSuffix(parts[2], ".svg")
	if !validateRepoParam(owner) || !validateRepoParam(repo) {
		http.Error(w, errInvalidRepoID.Error(), http.StatusBadRequest)
		return
	}
	if owners := allowedOwnersSet(); owners != nil && !owners[strings.ToLower(owner)] {
		http.Error(w, "owner not allowed", http.StatusForbidden)
		return
	}

	theme := "light"
	if r.URL.Query().Get("theme") == "dark" {
		theme = "dark"
	}

	key := strings.ToLower(owner + "/" + repo)

	cacheMu.Lock()
	ent, hasStale := cache[key]
	var staleBranch, staleMetaETag, staleCommitsETag string
	var stalePrivate bool
	if hasStale {
		staleBranch = ent.defaultBranch
		stalePrivate = ent.isPrivate
		staleMetaETag = ent.metaETag
		staleCommitsETag = ent.commitsETag
		if time.Since(ent.fetchedAt) < cacheTTL {
			if ent.isPrivate && !privateRepoAllowed(owner) {
				deleteCacheKeyLocked(key)
				cacheMu.Unlock()
				http.Error(w, "private repository access denied", http.StatusForbidden)
				return
			}
			ent.lastAccess = time.Now()
			isPriv := ent.isPrivate
			svg := getOrRenderSVG(ent, owner, repo, theme)
			cacheMu.Unlock()
			if !isPriv {
				recordRepo(owner, repo)
			}
			serveSVG(w, r, svg)
			return
		}
	}
	cacheMu.Unlock()

	val, err := fetchSF.Do(key, func() (interface{}, error) {
		// 二次检查，防止并发唤醒后重复请求
		cacheMu.Lock()
		if cur, ok := cache[key]; ok && time.Since(cur.fetchedAt) < cacheTTL {
			cur.lastAccess = time.Now()
			cacheMu.Unlock()
			return cur, nil
		}
		cacheMu.Unlock()

		fetchCtx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
		defer cancel()

		res, fetchErr := fetchCommitsConditional(fetchCtx, owner, repo, staleBranch, stalePrivate, staleMetaETag, staleCommitsETag)
		if fetchErr != nil {
			return nil, fetchErr
		}

		now := time.Now()
		if res.notModified {
			cacheMu.Lock()
			if cur, ok := cache[key]; ok {
				cur.defaultBranch = res.defaultBranch
				cur.isPrivate = res.isPrivate
				cur.metaETag = res.metaETag
				cur.fetchedAt = now
				cur.lastAccess = now
				cacheMu.Unlock()
				return cur, nil
			}
			cacheMu.Unlock()
			// 若在途期间旧缓存被淘汰导致 304 无数据可复用，去掉 ETag 重新完整拉取一次
			res, fetchErr = fetchCommitsConditional(fetchCtx, owner, repo, "", false, "", "")
			if fetchErr != nil {
				return nil, fetchErr
			}
		}

		newEnt := &cacheEnt{
			commits:       res.commits,
			defaultBranch: res.defaultBranch,
			isPrivate:     res.isPrivate,
			metaETag:      res.metaETag,
			commitsETag:   res.commitsETag,
			fetchedAt:     now,
			lastAccess:    now,
			svgs:          make(map[string]string, 2),
			sizeBytes:     estimateCommitsBytes(res.commits),
			owner:         owner,
			repo:          repo,
		}
		cacheMu.Lock()
		putCacheEntryLocked(key, newEnt)
		cacheMu.Unlock()
		return newEnt, nil
	})

	if err != nil {
		log.Printf("fetch failed for %s/%s: %v", owner, repo, err)
		if errors.Is(err, errRepoNotFound) {
			cacheMu.Lock()
			deleteCacheKeyLocked(key)
			cacheMu.Unlock()
			http.Error(w, "repository not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, errPrivateRepo) {
			cacheMu.Lock()
			deleteCacheKeyLocked(key)
			cacheMu.Unlock()
			http.Error(w, "private repository access denied", http.StatusForbidden)
			return
		}
		// 仅在瞬时故障（如 GitHub 限流或网络抖动）时回退到过期缓存，保证 README 不出现坏图
		cacheMu.Lock()
		if stale, ok := cache[key]; ok {
			if stale.isPrivate && !privateRepoAllowed(owner) {
				deleteCacheKeyLocked(key)
				cacheMu.Unlock()
				http.Error(w, "private repository access denied", http.StatusForbidden)
				return
			}
			stale.lastAccess = time.Now()
			isPriv := stale.isPrivate
			svg := getOrRenderSVG(stale, owner, repo, theme)
			cacheMu.Unlock()
			if !isPriv {
				recordRepo(owner, repo)
			}
			serveSVG(w, r, svg)
			return
		}
		cacheMu.Unlock()
		http.Error(w, "failed to fetch repository data", http.StatusBadGateway)
		return
	}

	fetchedEnt := val.(*cacheEnt)
	cacheMu.Lock()
	fetchedEnt.lastAccess = time.Now()
	isPriv := fetchedEnt.isPrivate
	svg := getOrRenderSVG(fetchedEnt, owner, repo, theme)
	cacheMu.Unlock()

	if !isPriv {
		recordRepo(owner, repo)
	}
	serveSVG(w, r, svg)
}

func serveSVG(w http.ResponseWriter, r *http.Request, svg string) {
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	// GitHub 的图片代理 Camo 按源站 Cache-Control 缓存：5 分钟上限让合并新 PR 后图能及时刷新；
	// 服务端另有 10 分钟缓存 + ETag 304 续期 + 拉取失败回退旧图，整体刷新时延约 15 分钟内
	w.Header().Set("Cache-Control", "public, max-age=300")
	if r.Method == http.MethodHead {
		return
	}
	io.WriteString(w, svg)
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cacheMu.Lock()
	cached := len(cache)
	cacheMu.Unlock()

	registryMu.Lock()
	registered := len(registry)
	registryMu.Unlock()

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if r.Method == http.MethodHead {
		return
	}
	fmt.Fprintf(w, `{"status":"ok","cached_repos":%d,"registered_repos":%d}`, cached, registered)
}

// ---------- 已接入仓库登记（延迟异步落盘，避免请求热路径同步写盘） ----------

type repoStat struct {
	Owner     string    `json:"owner"`
	Repo      string    `json:"repo"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	Count     int       `json:"count"`
}

var (
	registryMu      sync.Mutex
	registryFlushMu sync.Mutex
	registry        = map[string]*repoStat{}
	registryDirty   bool
	registryGen     uint64
	registryPath    = resolveRegistryPath()
)

func resolveRegistryPath() string {
	if v := os.Getenv("GRAPH_REGISTRY"); v != "" {
		return v
	}
	const prodDir = "/www/wwwroot/git-graph"
	if info, err := os.Stat(prodDir); err == nil && info.IsDir() {
		return filepath.Join(prodDir, "repos.json")
	}
	if wd, err := os.Getwd(); err == nil && isDirWritable(wd) {
		return filepath.Join(wd, "repos.json")
	}
	return filepath.Join(os.TempDir(), "git-graph-repos.json")
}

func isDirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".write-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func loadRegistry() {
	data, err := os.ReadFile(registryPath)
	if err == nil {
		var list []*repoStat
		if json.Unmarshal(data, &list) == nil {
			registryMu.Lock()
			for _, s := range list {
				if s == nil || !validateRepoParam(s.Owner) || !validateRepoParam(s.Repo) {
					continue
				}
				k := strings.ToLower(s.Owner + "/" + s.Repo)
				if cur, exists := registry[k]; exists {
					if !s.FirstSeen.IsZero() && (cur.FirstSeen.IsZero() || s.FirstSeen.Before(cur.FirstSeen)) {
						cur.FirstSeen = s.FirstSeen
					}
					if s.LastSeen.After(cur.LastSeen) {
						cur.LastSeen = s.LastSeen
						cur.Owner = s.Owner
						cur.Repo = s.Repo
					}
					cur.Count += s.Count
				} else {
					registry[k] = s
				}
			}
			registryMu.Unlock()
			return
		}
	}
	// 首次启动：把已确认接入（README 已嵌图并验证）的仓库作为种子写入
	seeds := [][2]string{
		{"mindnext-ai", "spatial-recon"},
		{"mindnext-ai", "git-graph-service"},
		{"mindnext-ai", "FISH"},
		{"mindnext-ai", "forza-horizon-vision-autopilot"},
		{"mindnext-ai", "mindnext-official-website"},
		{"mindnext-ai", "recall-mcp"},
		{"mindnext-ai", "civic-service-agent"},
	}
	now := time.Now()
	registryMu.Lock()
	for _, sd := range seeds {
		registry[strings.ToLower(sd[0]+"/"+sd[1])] = &repoStat{
			Owner: sd[0], Repo: sd[1], FirstSeen: now, LastSeen: now, Count: 1,
		}
	}
	registryDirty = true
	registryGen++
	registryMu.Unlock()
	flushRegistry()
}

func flushRegistry() {
	registryFlushMu.Lock()
	defer registryFlushMu.Unlock()

	registryMu.Lock()
	if !registryDirty {
		registryMu.Unlock()
		return
	}
	snapGen := registryGen
	list := make([]*repoStat, 0, len(registry))
	for _, s := range registry {
		cp := *s
		list = append(list, &cp)
	}
	registryMu.Unlock()

	sort.Slice(list, func(i, j int) bool { return list[i].LastSeen.After(list[j].LastSeen) })
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		log.Printf("marshal registry failed: %v", err)
		return
	}
	if dir := filepath.Dir(registryPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Printf("create registry dir failed: %v", err)
			return
		}
	}
	tmp := registryPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		log.Printf("write registry failed: %v", err)
		return
	}
	if err := os.Rename(tmp, registryPath); err != nil {
		log.Printf("rename registry failed: %v", err)
		return
	}

	// 仅在写盘成功且期间未有新写入时清除脏标记
	registryMu.Lock()
	if registryGen == snapGen {
		registryDirty = false
	}
	registryMu.Unlock()
}

func recordRepo(owner, repo string) {
	registryMu.Lock()
	defer registryMu.Unlock()
	key := strings.ToLower(owner + "/" + repo)
	now := time.Now()
	if s, ok := registry[key]; ok {
		s.LastSeen = now
		s.Count++
		registryDirty = true
		registryGen++
		return
	}
	if !publicRegisterEnabled() {
		return
	}
	if len(registry) >= maxRegistrySize {
		// 淘汰最久未访问（且访问次数较少）的旧记录，防止公开收录被占满
		var victimKey string
		var victim *repoStat
		for k, v := range registry {
			if victim == nil || v.LastSeen.Before(victim.LastSeen) {
				victimKey = k
				victim = v
			}
		}
		if victimKey != "" {
			delete(registry, victimKey)
		}
	}
	registry[key] = &repoStat{Owner: owner, Repo: repo, FirstSeen: now, LastSeen: now, Count: 1}
	registryDirty = true
	registryGen++
}

func firstHeaderVal(v string) string {
	if i := strings.IndexByte(v, ','); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

func requestOrigin(r *http.Request) string {
	scheme := "https"
	if proto := firstHeaderVal(r.Header.Get("X-Forwarded-Proto")); proto == "http" || proto == "https" {
		scheme = proto
	} else if r.TLS == nil && (strings.HasPrefix(r.Host, "127.0.0.1") || strings.HasPrefix(r.Host, "localhost")) {
		scheme = "http"
	}
	host := firstHeaderVal(r.Header.Get("X-Forwarded-Host"))
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\@") {
		host = r.Host
	}
	if host == "" {
		host = "graph.mindnext.cn"
	}
	return scheme + "://" + host
}

func handleHome(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	registryMu.Lock()
	list := make([]*repoStat, 0, len(registry))
	for _, s := range registry {
		cp := *s
		list = append(list, &cp)
	}
	registryMu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].LastSeen.After(list[j].LastSeen) })

	origin := html.EscapeString(requestOrigin(r))
	var b strings.Builder
	b.WriteString(homeCSS)
	fmt.Fprintf(&b, `<div class="count">已接入 %d 个仓库</div><main class="grid">`, len(list))
	for _, s := range list {
		full := html.EscapeString(s.Owner + "/" + s.Repo)
		escPath := url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Repo)
		fmt.Fprintf(&b, `<a class="card" href="https://github.com/%s" target="_blank" rel="noopener">
<div class="thumb"><img src="/graph/%s.svg" alt="%s 分支与合并全景" loading="lazy"></div>
<div class="meta"><span class="name">%s</span><span class="sub">%s 接入 · 已生成 %d 次</span></div>
</a>`, escPath, escPath, full, full, s.FirstSeen.Format("2006-01-02"), s.Count)
	}
	fmt.Fprintf(&b, `</main>
<section class="join">
<h2>把你的仓库加进来</h2>
<p>把下面这一行粘进仓库的 README，替换成你的用户名和仓库名。图由本服务实时生成，合并新 PR 后自动更新；第一次生成后，你的仓库会自动出现在这里。</p>
<code>![分支与合并全景](%s/graph/用户名/仓库名.svg)</code>
</section>
<footer>git-graph-service · 开源在 <a href="https://github.com/mindnext-ai/git-graph-service">mindnext-ai/git-graph-service</a></footer>
</body></html>`, origin)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method == http.MethodHead {
		return
	}
	io.WriteString(w, b.String())
}

const homeCSS = `<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>分支与合并全景 · 已接入的仓库</title>
<style>
:root{--bg:#f7f8fa;--card:#ffffff;--text:#111827;--muted:#6b7280;--border:#e5e7eb;--accent:#2563eb}
@media (prefers-color-scheme: dark){:root{--bg:#0b1220;--card:#111a2e;--text:#e5e7eb;--muted:#9ca3af;--border:#1f2b44;--accent:#5b9bff}}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--text);font-family:-apple-system,'PingFang SC','Hiragino Sans GB','Microsoft YaHei','Noto Sans CJK SC',sans-serif}
header{max-width:1080px;margin:0 auto;padding:56px 24px 8px}
h1{font-size:32px;margin:0 0 10px;letter-spacing:.5px}
.lead{color:var(--muted);font-size:16px;line-height:1.7;margin:0;max-width:640px}
.count{max-width:1080px;margin:28px auto 0;padding:0 24px;color:var(--muted);font-size:14px}
.grid{max-width:1080px;margin:14px auto 0;padding:0 24px;display:grid;grid-template-columns:repeat(auto-fill,minmax(320px,1fr));gap:18px}
.card{display:block;background:var(--card);border:1px solid var(--border);border-radius:16px;overflow:hidden;text-decoration:none;color:inherit;transition:transform .18s ease,box-shadow .18s ease}
.card:hover{transform:translateY(-3px);box-shadow:0 12px 32px rgba(17,24,39,.12)}
.thumb{height:176px;background:#FBFAF6;border-bottom:1px solid var(--border);overflow:hidden}
.thumb img{width:100%;height:100%;object-fit:cover;object-position:top left;display:block}
.meta{padding:14px 16px;display:flex;flex-direction:column;gap:4px}
.name{font-weight:600;font-size:15px;word-break:break-all}
.sub{color:var(--muted);font-size:13px}
.join{max-width:1080px;margin:44px auto 0;padding:0 24px}
.join h2{font-size:20px;margin:0 0 8px}
.join p{color:var(--muted);line-height:1.7;margin:0 0 12px;max-width:680px}
.join code{display:block;background:var(--card);border:1px solid var(--border);border-radius:12px;padding:14px 16px;font-size:13.5px;overflow-x:auto;white-space:nowrap}
footer{max-width:1080px;margin:36px auto 0;padding:0 24px 44px;color:var(--muted);font-size:13px}
footer a{color:var(--accent);text-decoration:none}
</style></head><body>
<header><h1>分支与合并全景</h1>
<p class="lead">把 GitHub 仓库的分支与合并历史实时生成一张全景图，嵌进 README 自动更新。下面是已经接入的仓库，点任意一张卡片前往仓库主页。</p></header>
`

func main() {
	loadRegistry()
	port := os.Getenv("PORT")
	if port == "" {
		port = "8090"
	}
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "127.0.0.1"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/graph/", graphHandler)
	mux.HandleFunc("/healthz", healthHandler)
	mux.HandleFunc("/", handleHome)

	srv := &http.Server{
		Addr:              addr + ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				flushRegistry()
			case <-ctx.Done():
				return
			}
		}
	}()

	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		flushRegistry()
	}()

	log.Printf("listening on %s:%s", addr, port)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		stop()
		<-shutdownDone
		log.Fatal(err)
	}
	stop()
	<-shutdownDone
}
