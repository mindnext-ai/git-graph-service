// git-graph-service: 把 GitHub 仓库的分支与合并历史实时生成一张全景 SVG。
// 用法: /graph/{owner}/{repo}.svg  —— 嵌进 README 后，每次有人打开仓库主页都会拉到最新图。
// 环境变量: PORT(默认 8090)、GITHUB_TOKEN(私有仓库必填，细粒度只读即可)、GRAPH_FIXTURE(本地测试用提交 JSON)
package main

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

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
}

func ghGet(url string, out interface{}) error {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "git-graph-service")
	if tok := os.Getenv("GITHUB_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("github %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func fetchCommits(owner, repo string) ([]ghCommit, error) {
	if fx := os.Getenv("GRAPH_FIXTURE"); fx != "" {
		data, err := os.ReadFile(fx)
		if err != nil {
			return nil, err
		}
		var commits []ghCommit
		if err := json.Unmarshal(data, &commits); err != nil {
			return nil, err
		}
		return commits, nil
	}
	var meta ghRepo
	if err := ghGet(fmt.Sprintf("https://api.github.com/repos/%s/%s", owner, repo), &meta); err != nil {
		return nil, err
	}
	var all []ghCommit
	for page := 1; page <= 15; page++ {
		var batch []ghCommit
		url := fmt.Sprintf("https://api.github.com/repos/%s/%s/commits?sha=%s&per_page=100&page=%d",
			owner, repo, meta.DefaultBranch, page)
		if err := ghGet(url, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			break
		}
	}
	return all, nil
}

// ---------- 布局 ----------

const (
	colMain  = "#2563EB"
	laneGap  = 150.0
	colStart = 95.0
	colStep  = 172.0
)

var palette = []string{"#7C3AED", "#059669", "#D97706", "#DB2777", "#0891B2", "#9333EA", "#65A30D"}

type node struct {
	sha, title, sub, kind string // kind: root/normal/merge/head
	x, y                  float64
	color                 string
	layer                 int
	col                   int // 排版列：分支提交按「距合并点几步」右对齐到合并点前，缺省等于 layer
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

var prMergeRe = regexp.MustCompile(`^Merge pull request #(\d+) from \S+/(\S+)`)

func firstLine(msg string) string {
	if i := strings.Index(msg, "\n"); i >= 0 {
		return msg[:i]
	}
	return msg
}

func truncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

func buildLayout(commits []ghCommit) *layout {
	bySha := map[string]*ghCommit{}
	for i := range commits {
		c := &commits[i]
		bySha[c.Sha] = c
	}
	if len(commits) == 0 {
		return &layout{bySha: map[string]*node{}}
	}
	head := commits[0].Sha

	// 主干：从 HEAD 沿第一父回溯
	mainSet := map[string]bool{}
	for cur := head; ; {
		mainSet[cur] = true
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

	// layer：到根的最长路径（决定列）
	layerMemo := map[string]int{}
	var layerOf func(sha string, depth int) int
	layerOf = func(sha string, depth int) int {
		if v, ok := layerMemo[sha]; ok {
			return v
		}
		if depth > 2500 {
			return 0
		}
		c := bySha[sha]
		if c == nil {
			return -1
		}
		max := -1
		for _, p := range c.Parents {
			if _, ok := bySha[p.Sha]; ok {
				if l := layerOf(p.Sha, depth+1); l > max {
					max = l
				}
			}
		}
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
	// 主干从旧到新遍历，找合并提交
	var mainChron []string
	for cur := head; ; {
		mainChron = append([]string{cur}, mainChron...)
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
	for _, m := range mainChron {
		c := bySha[m]
		if len(c.Parents) < 2 {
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
		if m2 := prMergeRe.FindStringSubmatch(firstLine(c.Commit.Message)); m2 != nil {
			seg.pr = m2[1]
			seg.branch = m2[2]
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
	// 若同侧多条分支在列上重叠，靠叠放解决；重叠判定略（短命分支场景可接受）

	maxLayer := 0
	for sha := range bySha {
		if l := layerOf(sha, 0); l > maxLayer {
			maxLayer = l
		}
	}
	L := &layout{bySha: map[string]*node{}, merges: len(segs), segs: len(segs)}

	for sha, c := range bySha {
		n := &node{sha: sha, color: colMain, layer: layerOf(sha, 0), sub: sha[:7]}
		n.col = n.layer
		if seg, ok := segOf[sha]; ok {
			n.color = seg.color
			n.laneOff = float64(seg.side) * float64(seg.lane+1)
		}
		msg := firstLine(c.Commit.Message)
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
			} else {
				n.title = truncRunes(msg, 13)
			}
		} else if strings.HasPrefix(msg, "Merge branch") {
			n.title = "合入 main 最新"
		} else {
			n.title = truncRunes(msg, 13)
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
				e.color = segOf[p.Sha].color // 分支头并入主干的合并边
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
	// 长寿分支在 layer 空间会被撑出大跨度（斜穿全图的长弧），右对齐后分支贴着合并点，
	// 只留一条回分叉点的浅弧，画面整齐得多（GitKraken 式泳道）。
	for _, seg := range segs {
		ml := layerOf(seg.merge, 0)
		for i, sha := range seg.commits {
			if n, ok := L.bySha[sha]; ok {
				n.col = ml - 1 - i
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
		hi := layerOf(seg.merge, 0)
		if mn, ok := L.bySha[seg.merge]; ok && mn != nil {
			hi = mn.col
		}
		L.labels = append(L.labels, branchLabel{
			layerF:  (float64(lo) + float64(hi)) / 2,
			laneOff: float64(seg.side) * float64(seg.lane+1),
			side:    seg.side, color: seg.color, text: seg.branch,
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
const wrapThreshold = 48
const wrapCols = 40

func finalizeLayout(L *layout, maxCol, upCount, downCount int) {
	cols := maxCol + 1
	if cols <= wrapThreshold {
		mainY := 108.0 + float64(upCount)*laneGap + 48
		L.mainY = mainY
		L.w = colStart + float64(maxCol)*colStep + 95
		L.h = mainY + float64(downCount)*laneGap + 118
		for _, n := range L.nodes {
			n.x = colStart + float64(n.col)*colStep
			n.y = mainY + n.laneOff*laneGap
			n.rowMainY = mainY
		}
		for i := range L.labels {
			lb := &L.labels[i]
			lb.x = colStart + lb.layerF*colStep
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
	const step = 150.0
	const gap = 110.0
	upL := upCount
	if upL > 3 {
		upL = 3
	}
	downL := downCount
	if downL > 3 {
		downL = 3
	}
	L.rows = (cols + wrapCols - 1) / wrapCols
	L.rowH = float64(upL+downL)*gap + 215
	L.w = colStart + float64(wrapCols)*step + 55
	L.h = 108 + float64(L.rows)*L.rowH + 30
	fold := func(off float64) float64 {
		if off == 0 {
			return 0
		}
		f := math.Mod(math.Abs(off)-1, 3) + 1
		if off < 0 {
			return -f
		}
		return f
	}
	rowMainY := func(r int) float64 {
		return 108 + float64(r)*L.rowH + float64(upL)*gap + 62
	}
	L.rowMainY0 = rowMainY(0)
	L.mainY = L.rowMainY0
	pos := func(layerF float64) (float64, int) {
		r := int(layerF) / wrapCols
		k := layerF - float64(r*wrapCols)
		if r%2 == 1 {
			k = float64(wrapCols-1) - k
		}
		return colStart + k*step, r
	}
	for _, n := range L.nodes {
		x, r := pos(float64(n.col))
		n.x = x
		n.rowMainY = rowMainY(r)
		n.y = n.rowMainY + fold(n.laneOff)*gap
	}
	for i := range L.labels {
		lb := &L.labels[i]
		x, r := pos(lb.layerF)
		lb.x = x
		y := rowMainY(r) + fold(lb.laneOff)*gap
		if lb.side > 0 {
			lb.y = y + 52
		} else {
			lb.y = y - 40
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
	if a.y == b.y {
		return fmt.Sprintf("M %.0f %.0f L %.0f %.0f", a.x, a.y, b.x, b.y)
	}
	dx := math.Max(40, (b.x-a.x)*0.5)
	return fmt.Sprintf("M %.0f %.0f C %.0f %.0f, %.0f %.0f, %.0f %.0f", a.x, a.y, a.x+dx, a.y, b.x-dx, b.y, b.x, b.y)
}

func renderSVG(L *layout, owner, repo string) string {
	var sb strings.Builder
	W, H := L.w, L.h
	fmt.Fprintf(&sb, `<svg xmlns="http://www.w3.org/2000/svg" width="%.0f" height="%.0f" viewBox="0 0 %.0f %.0f" font-family="-apple-system, 'PingFang SC', 'Hiragino Sans GB', 'Microsoft YaHei', 'Noto Sans CJK SC', sans-serif">`, W, H, W, H)
	fmt.Fprintf(&sb, `<rect width="%.0f" height="%.0f" rx="18" fill="#FBFAF6"/>`, W, H)
	if !L.wrapped {
		for gx := 30.0; gx < W-10; gx += 26 {
			for gy := 100.0; gy < H-16; gy += 26 {
				fmt.Fprintf(&sb, `<circle cx="%.0f" cy="%.0f" r="1.1" fill="#E4E0D4"/>`, gx, gy)
			}
		}
	}
	fmt.Fprintf(&sb, `<text x="36" y="46" font-size="25" font-weight="700" fill="#1F2937">%s · 分支与合并全景</text>`, html.EscapeString(repo))
	fmt.Fprintf(&sb, `<text x="36" y="74" font-size="13.5" fill="#6B7280">%s/%s — %d 条分支、%d 次 PR 合并，数据实时来自 GitHub</text>`,
		html.EscapeString(owner), html.EscapeString(repo), L.segs, L.merges)
	fmt.Fprintf(&sb, `<text x="%.0f" y="46" font-size="12" fill="#9CA3AF" text-anchor="end">%s</text>`, W-36, time.Now().Format("2006-01-02"))
	// main 标签：单行模式一个；换行模式每行一个
	mainTag := func(my float64) {
		fmt.Fprintf(&sb, `<rect x="36" y="%.0f" width="58" height="22" rx="11" fill="%s" opacity="0.12"/>`, my-34, colMain)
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
		fmt.Fprintf(&sb, `<rect x="%.0f" y="%.0f" width="%.0f" height="22" rx="11" fill="%s" opacity="0.13"/>`, lb.x-wpx/2, lb.y-15, wpx, lb.color)
		fmt.Fprintf(&sb, `<text x="%.0f" y="%.0f" font-size="12.5" font-weight="600" fill="%s" text-anchor="middle">%s</text>`, lb.x, lb.y, lb.color, html.EscapeString(lb.text))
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
		fmt.Fprintf(&sb, `<rect x="%.0f" y="%.0f" width="%.0f" height="%.0f" rx="9" fill="#FFFFFF" stroke="#E3E1D8" stroke-width="1"/>`, cx, cy, cw, ch)
		fmt.Fprintf(&sb, `<rect x="%.0f" y="%.0f" width="3.5" height="%.0f" rx="1.75" fill="%s"/>`, cx, cy+6, ch-12, n.color)
		fmt.Fprintf(&sb, `<text x="%.0f" y="%.0f" font-size="12.5" font-weight="600" fill="#374151">%s</text>`, cx+13, cy+17, html.EscapeString(n.title))
		fmt.Fprintf(&sb, `<text x="%.0f" y="%.0f" font-size="10.5" fill="#9CA3AF">%s</text>`, cx+13, cy+33, html.EscapeString(n.sub))
	}
	for _, n := range L.nodes {
		switch n.kind {
		case "merge":
			fmt.Fprintf(&sb, `<circle cx="%.0f" cy="%.0f" r="12" fill="%s" stroke="#FFFFFF" stroke-width="3.5"/><circle cx="%.0f" cy="%.0f" r="4" fill="#FFFFFF"/>`, n.x, n.y, n.color, n.x, n.y)
		case "head":
			fmt.Fprintf(&sb, `<circle cx="%.0f" cy="%.0f" r="13" fill="%s" stroke="#FFFFFF" stroke-width="3.5"/><circle cx="%.0f" cy="%.0f" r="4.5" fill="#FFFFFF"/>`, n.x, n.y, n.color, n.x, n.y)
		case "root":
			fmt.Fprintf(&sb, `<circle cx="%.0f" cy="%.0f" r="11" fill="#FFFFFF" stroke="%s" stroke-width="4"/>`, n.x, n.y, n.color)
		default:
			fmt.Fprintf(&sb, `<circle cx="%.0f" cy="%.0f" r="9.5" fill="#FFFFFF" stroke="%s" stroke-width="4"/>`, n.x, n.y, n.color)
		}
	}
	sb.WriteString(`</svg>`)
	return sb.String()
}

// ---------- HTTP ----------

type cacheEnt struct {
	svg string
	at  time.Time
}

var (
	cacheMu sync.Mutex
	cache   = map[string]cacheEnt{}
)

func graphHandler(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "graph" {
		http.NotFound(w, r)
		return
	}
	owner, repo := parts[1], strings.TrimSuffix(parts[2], ".svg")
	key := owner + "/" + repo
	cacheMu.Lock()
	ent, hasStale := cache[key]
	if hasStale && time.Since(ent.at) < 10*time.Minute {
		cacheMu.Unlock()
		recordRepo(owner, repo)
		serveSVG(w, ent.svg)
		return
	}
	cacheMu.Unlock()
	commits, err := fetchCommits(owner, repo)
	if err != nil {
		// 拉取失败（如 GitHub 未认证限流）时优先回退到过期缓存，保证 README 不出现坏图
		if hasStale {
			recordRepo(owner, repo)
			serveSVG(w, ent.svg)
			return
		}
		http.Error(w, "fetch failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	svg := renderSVG(buildLayout(commits), owner, repo)
	cacheMu.Lock()
	cache[key] = cacheEnt{svg: svg, at: time.Now()}
	cacheMu.Unlock()
	recordRepo(owner, repo)
	serveSVG(w, svg)
}

func serveSVG(w http.ResponseWriter, svg string) {
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	// GitHub 的图片代理 Camo 按源站 Cache-Control 缓存：5 分钟上限让合并新 PR 后图能及时刷新；
	// 服务端另有 10 分钟缓存 + 拉取失败回退旧图，整体刷新时延约 15 分钟内
	w.Header().Set("Cache-Control", "public, max-age=300")
	io.WriteString(w, svg)
}

// ---------- 已接入仓库登记 ----------
// 每成功生成一次全景图就登记一条，持久化到 JSON 文件；首页据此展示「已接入的仓库」。

type repoStat struct {
	Owner     string    `json:"owner"`
	Repo      string    `json:"repo"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	Count     int       `json:"count"`
}

var (
	registryMu   sync.Mutex
	registry     = map[string]*repoStat{}
	registryPath = func() string {
		if v := os.Getenv("GRAPH_REGISTRY"); v != "" {
			return v
		}
		return "/www/wwwroot/git-graph/repos.json"
	}()
)

func loadRegistry() {
	data, err := os.ReadFile(registryPath)
	if err == nil {
		var list []*repoStat
		if json.Unmarshal(data, &list) == nil {
			registryMu.Lock()
			for _, s := range list {
				registry[s.Owner+"/"+s.Repo] = s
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
		registry[sd[0]+"/"+sd[1]] = &repoStat{Owner: sd[0], Repo: sd[1], FirstSeen: now, LastSeen: now, Count: 1}
	}
	saveRegistryLocked()
	registryMu.Unlock()
}

func saveRegistryLocked() {
	list := make([]*repoStat, 0, len(registry))
	for _, s := range registry {
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].LastSeen.After(list[j].LastSeen) })
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	tmp := registryPath + ".tmp"
	if os.WriteFile(tmp, data, 0o644) == nil {
		os.Rename(tmp, registryPath)
	}
}

func recordRepo(owner, repo string) {
	registryMu.Lock()
	defer registryMu.Unlock()
	key := owner + "/" + repo
	now := time.Now()
	if s, ok := registry[key]; ok {
		s.LastSeen = now
		s.Count++
	} else {
		registry[key] = &repoStat{Owner: owner, Repo: repo, FirstSeen: now, LastSeen: now, Count: 1}
	}
	saveRegistryLocked()
}

func handleHome(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	registryMu.Lock()
	list := make([]*repoStat, 0, len(registry))
	for _, s := range registry {
		list = append(list, s)
	}
	registryMu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].LastSeen.After(list[j].LastSeen) })

	var b strings.Builder
	b.WriteString(homeCSS)
	fmt.Fprintf(&b, `<div class="count">已接入 %d 个仓库</div><main class="grid">`, len(list))
	for _, s := range list {
		full := html.EscapeString(s.Owner + "/" + s.Repo)
		fmt.Fprintf(&b, `<a class="card" href="https://github.com/%s" target="_blank" rel="noopener">
<div class="thumb"><img src="/graph/%s.svg" alt="%s 分支与合并全景" loading="lazy"></div>
<div class="meta"><span class="name">%s</span><span class="sub">%s 接入 · 已生成 %d 次</span></div>
</a>`, full, full, full, full, s.FirstSeen.Format("2006-01-02"), s.Count)
	}
	b.WriteString(`</main>
<section class="join">
<h2>把你的仓库加进来</h2>
<p>把下面这一行粘进仓库的 README，替换成你的用户名和仓库名。图由 graph.mindnext.cn 实时生成，合并新 PR 后自动更新；第一次生成后，你的仓库会自动出现在这里。</p>
<code>![分支与合并全景](https://graph.mindnext.cn/graph/用户名/仓库名.svg)</code>
</section>
<footer>git-graph-service · 开源在 <a href="https://github.com/mindnext-ai/git-graph-service">mindnext-ai/git-graph-service</a></footer>
</body></html>`)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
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
.thumb{height:176px;background:#fff;border-bottom:1px solid var(--border);overflow:hidden}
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
	http.HandleFunc("/graph/", graphHandler)
	http.HandleFunc("/", handleHome)
	log.Printf("listening on %s:%s", addr, port)
	log.Fatal(http.ListenAndServe(addr+":"+port, nil))
}
