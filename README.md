# git-graph-service

把 GitHub 仓库的**分支与合并历史**实时生成一张全景 SVG 的小服务，效果对标 Star History：
README 里嵌一行图片地址，每次有人打开仓库主页，图都会按仓库最新状态重新生成。

一个项目从头到尾是怎么长出来的——main 主干、每条分支从哪里分叉、在上面走了哪些提交、又通过哪个 PR 合并回来——一图看全，像一张思维导图。

## 本仓库的分支与合并全景

![分支与合并全景](https://graph.mindnext.cn/graph/mindnext-ai/git-graph-service.svg)

## 在线示例

下图是本服务为 [spatial-recon](https://github.com/mindnext-ai/spatial-recon) 仓库实时生成的全景图（由作者自托管的实例渲染）：

![分支与合并全景](https://graph.mindnext.cn/graph/mindnext-ai/spatial-recon.svg)

## 特性

- **零维护**：图随仓库状态自动更新，合并新 PR 后约 15 分钟内刷新（服务端缓存与 GitHub 图片代理缓存叠加）
- **真实拓扑**：基于提交的父子关系排版，不是示意图；分支侧合入主干（如把 main 合进功能分支）画虚线
- **极轻量**：Go 标准库单文件实现，无第三方依赖，运行时内存约 6MB
- **通用**：任何 GitHub 仓库可用，公开仓库免令牌，私有仓库给一个只读令牌即可
- **仓库展厅**：服务首页会展示所有已接入的仓库（生成过一次全景图就会自动登记上榜），带各自的实时全景图预览

## 排版模式

按仓库的列数（提交拓扑的层数）自动选排版，不用配置：

- **单行模式**（列数 ≤ 48）：主干一条横线走到底，分支挂在主干上下，适合中小仓库
- **思维导图模式**（列数 > 48）：主干改走蛇形换行，每行 40 列，分支就近挂在它所在那行主干的上下方，整段历史收成一张海报，不再拉成一条长线

例如 931 个提交的 FISH 仓库走的就是思维导图模式；十几个提交的小仓库走单行模式。

## 怎么做

把全景图加到你自己的仓库，只要一步：

把这一行粘贴到你仓库的 README 里，将 `用户名` 和 `仓库名` 换成你自己的：

```markdown
![分支与合并全景](https://graph.mindnext.cn/graph/用户名/仓库名.svg)
```

完成。不用注册、不用部署、不用维护：图由 graph.mindnext.cn 实时生成，以后每次合并 PR，图约 15 分钟内自动刷新。

几点说明：

- 公开仓库直接可用；私有仓库读不到数据（需要令牌授权），请看下面的自部署部分
- 放在 README 顶部或任意位置都行，它就是一行普通的 Markdown 图片
- 上面的在线示例用的就是这个地址：`https://graph.mindnext.cn/graph/mindnext-ai/spatial-recon.svg`

## 原理

1. 调 GitHub REST API 拉取默认分支可达的全部提交（含 parent 关系，真实 API 返回里有）。
2. 沿第一父回溯得到 main 主干；每个合并提交的第二父回溯得到一条分支段。
3. 布局：横轴 = 到根的最长路径层级；分支按合并顺序交替排在主干上下，同侧用区间装箱共用泳道；分支侧合入主干（如把 main 合进功能分支）画虚线。列数超过 48 的大仓库切换**思维导图模式**：主干蛇形换行（每行 40 列），分支就近挂在所在行主干的上下方，整段历史收进一张海报，而不是拉成一条长线。
4. 渲染 SVG：节点挂提交信息卡（标题取提交信息首行，合并节点标「合并 PR #N」与分支名），5 分钟内存缓存。

## 接口

- `GET /` → 已接入仓库展厅页（HTML）
- `GET /graph/{owner}/{repo}.svg` → SVG 图片（支持 `?theme=dark` 切换深色主题）
- `GET /healthz` → 服务健康检查与缓存统计（JSON）
- README 嵌入：`![分支与合并全景](https://你的域名/graph/{owner}/{repo}.svg)`

## 运行

```bash
go build -o ggs .
GITHUB_TOKEN=<细粒度只读 PAT> PORT=8090 ./ggs
```

- 公开仓库可不给 token（速率上限低）；私有仓库需配置只读 PAT，并同时设置 `ALLOW_PRIVATE_REPOS=true` 与 `ALLOWED_OWNERS=<owner>`（默认拒绝私有仓库，且私有仓库不会自动登记到公开首页）。
- 可选环境变量：`ALLOWED_OWNERS`（逗号分隔的 owner 白名单）、`ALLOW_PRIVATE_REPOS`（默认 `false`）、`GRAPH_REGISTRY`（`repos.json` 持久化路径）、`GRAPH_PUBLIC_REGISTER=false`（关闭自动收录未登记仓库）。
- 本地测试：`GRAPH_FIXTURE=fixture_commits.json ./ggs` 用仓库真实拓扑的样例数据渲染，不联网。
- 单元测试：`go test -v ./...`

## 部署（systemd 示例）

```ini
[Unit]
Description=git-graph-service
After=network.target

[Service]
ExecStart=/opt/git-graph/ggs
Environment=PORT=8090
EnvironmentFile=/opt/git-graph/env
Restart=always
User=www

[Install]
WantedBy=multi-user.target
```

前面再挂一层 Nginx 反代到 127.0.0.1:8090，配 HTTPS 即可。

## License

MIT
