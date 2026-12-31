# web-search-mcp

轻量、单二进制的 Go MCP 服务器，基于官方 [`modelcontextprotocol/go-sdk`](https://github.com/modelcontextprotocol/go-sdk) 构建，面向 **Keenable、Tavily、豆包搜索、Firecrawl、知乎开放平台、腾讯元宝搜索、Jina、Exa、You.com、SearXNG、DuckDuckGo** 联网搜索与网页正文提取，在**路由检索策略**与**多 Key 轮询/冷却/配额管理**两个维度做了深度工程强化。

## 核心能力

### 1. 智能多 Key 轮询、实时配额同步与半开熔断（`internal/keypool`）
- **4 种选 Key 策略**：
  - `smart`（默认）：综合 **剩余配额/余额水位（55%）+ EMA 延迟（25%）+ 历史成功率（20%）** 自动打分，自动优先消耗剩余额度最多的 Key（例如把 `41/1000` 用到均衡，而不是继续压榨 `680/1000`）。
  - `least_used`：严格优先剩余配额最高 / 当月调用最少的 Key。
  - `round_robin`：健康 Key 间严格轮询。
  - `ordered`：按顺序优先第 1 把健康 Key，失败才切下一把。
- **多厂商实时余额/额度同步**：免费只读接口后台定时刷新，也可按需 `providers_status(refresh_quota=true)` 或 `--check --sync-quota` 立即拉取：
  - **Tavily**：每把 Key 并发调 `GET /usage`，解析 `key.usage / key.limit` 与 `account.plan_usage / plan_limit`；**额度耗尽（`used >= limit`）自动标为 `exhausted` 事前跳过**，不再白发请求撞 432。
  - **Keenable**：调 `GET /v1/billing` 获取组织可用美元余额（`account.balance.available.amount`）。
  - **知乎开放平台**：每把 Access Secret 调 `GET /api/v1/quota?APIIDs=...` 获取当日免费额度（不消耗业务额度），同步 `zhihu_search` / `global_search` 各自的剩余次数，用于状态展示与 `smart` 选 Key 加权；免费额度清零不会直接禁用 Secret（账号仍有付费余额时可继续调用，无余额时 API 返回 `30002` 触发冷却）。Access Secret 在 <https://developer.zhihu.com/profile> 生成。
- **指数退避 + 确定性抖动 + Half-Open 单飞探活**：
  - 连续失败按状态码基线指数退避（`429` 优先遵循 `Retry-After`，`401/403` 10m 起步，`402/432/433` 60m，`5xx`/超时 30s 起步，`400` 业务错不误杀 Key），加 ±10% 抖动防惊群。
  - 冷却到期后进入 `half_open`，**仅放行 1 个并发探活租约**（防恢复瞬间多并发同时撞崩），成功即清零恢复，失败立即升级退避。
- **无明文原子持久化（`state.json`）**：以 `SHA-256(provider:key)` 哈希存储冷却态、EMA 延迟、配额快照与 24h 滚动统计，重启不丢失状态，磁盘永不落盘明文 Key。
- **更多搜索 provider**：`exa`、`you` 需要 API Key；`duck` 使用 DuckDuckGo 无需 Key 的 HTML 搜索接口（非官方 API，可能被限流）。

### 2. 自适应路由、动态竞速与加权 RRF 融合（`internal/router` + `internal/query` + `internal/stats`）
- **5 种路由策略（Search 与 Fetch 独立统计）**：`adaptive`（默认，24h 滚动成功率 + P50/P90 延迟 + 实时 Key/配额水位 + 引擎级熔断）、`ordered`、`round_robin`、`fastest`、`cheapest`。
- **4 种检索并发模式**：
  - `single`（默认）：最低配额消耗，顺序自动故障转移。
  - `hedged`：默认启用 **Adaptive P90 动态竞速**（按主引擎 24h P90 延迟动态计算触发阈值，夹紧在 `400ms..3000ms`），主源慢于 P90 才拉起备源，先回胜出并立即取消慢请求。
  - `fused`：双引擎并行扇出 + **`fusion_grace` 宽限窗**（主源返回后最多等 2.5s，防慢源拖死）+ **URL 规范化 + 中英文标题 Jaccard 相似度去重**（去 `utm_*`/`fbclid`/`spm`/`#fragment`/`www.`，自动折叠 CSDN/掘金/Medium 等不同 URL 的同标题搬运镜像）+ **加权 RRF（`k=60`）+ 多源共识加权**（两家同时命中自动加分并标注 `[keenable+tavily]`）。
  - `auto`：自动识别查询意图，时效/新闻类走 `hedged`，普通查询走 `single`。
- **中英文意图感知路由 + 可选三层决策模型（`routing.decision_router`）**：自动识别 `site:` / `-site:`、中英文时间词（`今天`/`最近一周`/`this week`/`latest` 等）、语言（`zh`/`en`/`mixed`）与意图类型（`code_docs` / `fresh_news` / `academic` / `general`），在 `adaptive` 策略下自动按语种/意图加权；并可选接入外置决策模型（支持 System One `/v1/systemone` 如 `drex-latest`、Google Gemini Decisions `/v1beta/decisions` 如 `gemini-decision-1`（支持 Google AI Studio 直连或兼容 `/v1beta/decisions` 的自建网关），以及 OpenAI 兼容 `/v1/chat/completions` JSON 改写），支持可选跨协议 `fallback` 备选模型（主模型快速失败即刻切备、超时直接退本地规则避免双倍等待、连续失败自动冷却直切备并单飞半开探测），最终无感兜底至 0ms 本地规则，显式工具参数永远优先。
- **Singleflight 并发合并 + 双层缓存**：同一时刻并发发出相同 `web_search` 或 `web_fetch` 请求时自动合并为 1 次上游调用；`web_search` 默认 2m 短缓存（可 `no_cache=true` 绕过），`web_fetch` 默认 10m 缓存（`offset` 分页与 `web_read` 零重复扣费）。

### 3. 5 个 MCP 工具与双传输
- `web_search`：支持 `provider`（`keenable`、`tavily`、`doubao`、`firecrawl`、`zhihu` 站内搜索、`zhihu_global` 全网搜索、`yuanbao`、`jina`、`exa`、`you`、`searxng`、`duck`）、`strategy`（`single`/`hedged`/`fused`/`auto`）、`search_context_size`（`low`/`medium`/`high` 本地摘要字数预算，默认 `medium` 约 1500 runes，不透传给上游）、`no_cache`、`explain`（输出完整路由决策与各源耗时跟踪）。默认 `search_order` 自动包含 `doubao`、`firecrawl`、`zhihu_global`、`yuanbao`、`jina` 与 `searxng`（`searxng` 默认 `enabled: false`，启用前需在实例 `settings.yml` 的 `search.formats` 中开启 `json`）；`zhihu` 站内搜索默认不在路由链里，可用 `provider=zhihu` 调用或手动加入 `search_order`。
- `image_search`：支持独立 `routing.image_search_order`（留空自动沿用 `search_order`）与 `adaptive` 健康排序、缓存、并发合并及 `explain` 追踪，覆盖 `tavily`、`firecrawl`、`doubao`、`searxng`、`duck` 自动故障转移（也可通过 `provider` 显式指定），返回图片直链、尺寸与来源元数据。
- `web_fetch`：Keenable `/v1/fetch` → Tavily `/extract` → Firecrawl Scrape → Jina Reader → 本地 `go-readability` + `html-to-markdown`（带 SSRF IP Pinning 与 Windows 系统代理自动识别），支持单页 `url` 分页（`offset`）及 `urls` 批量并发抓取（最多 5 个 URL，受控并发 + 部分成功容错 + 水桶字数预算分配，全量正文自动缓存供 `web_read`/`offset` 零费用续读；支持 `explain` 输出 Routing-Trace）。
- `web_read`：中英文 CJK 分词 BM25 章节精读 + `content_id` 变更校验。
- `web_fetch` / `web_read`：可通过 `provider=firecrawl` 使用 Firecrawl v2 Scrape，返回 JavaScript 渲染后的 Markdown（需配置 `FIRECRAWL_API_KEY`）。
- `providers_status`：支持 `refresh_quota: true` 现场拉取最新余额、`provider` 过滤单个 provider、`verbose: true` 输出完整 Key pool/零流量统计；默认 compact 输出省略零流量 closed 统计并折叠 >5 Key 的池（保留不健康 Key + 2 个健康样本，用 `omitted_healthy_keys` / `omitted_unhealthy_keys` 标记省略数量），展示 24h Search/Fetch P50/P90、熔断状态、缓存/合并命中数和脱敏后的 Key 健康详情。

## 构建与运行

```powershell
# 构建 Windows 单二进制
go build -ldflags="-s -w" -o bin/web-search-mcp.exe ./cmd/web-search-mcp

# 交叉编译 Linux x86_64
$env:GOOS="linux"; $env:GOARCH="amd64"; go build -ldflags="-s -w" -o bin/web-search-mcp-linux-amd64 ./cmd/web-search-mcp

# 检查配置并同步实时余额/额度
.\bin\web-search-mcp.exe --config config.yaml --check --sync-quota

# stdio 模式（默认）
.\bin\web-search-mcp.exe --config config.yaml

# Streamable HTTP 模式
.\bin\web-search-mcp.exe --config config.yaml --transport http --addr 127.0.0.1:3430 --path /mcp
```

## 测试

```powershell
go test -race ./...
```


### Jina Search / Reader

配置 `JINA_API_KEY` / `JINA_API_KEYS`（或 `providers.jina.api_keys`，兼容旧单字段 `api_key`）后，`jina` provider 可通过多 Key 池轮询与冷却管理同时提供网页搜索和 JS/PDF 页面清洁 Markdown。它默认加入搜索与抓取候选链，但未配置 Key 时不会参与路由。Reader 返回内容后仍经过现有 `web_read` 的本地 BM25 分段阅读。
