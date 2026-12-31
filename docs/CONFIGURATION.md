# 配置与接入

## 1. 配置文件

从仓库根目录的 `config.example.yaml` 复制一份为 `config.yaml`。最小配置如下：

```yaml
server:
  transport: stdio
  request_timeout: 45s
  provider_timeout: 15s
  state_file: state.json

network:
  proxy: auto

routing:
  policy: adaptive
  search_strategy: single

providers:
  keenable:
    enabled: true
    api_keys:
      - "keen-your-key"
    key_strategy: smart
    allow_public: false
  tavily:
    enabled: true
    api_keys:
      - "tvly-your-key"
    key_strategy: smart
```

至少需要配置一个可用的搜索 provider。API Key 可以写在 YAML 中，也可以通过环境变量注入。没有 Key 且没有显式开启 Keenable public 模式时，搜索会返回“没有配置搜索 provider”。

### server

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `transport` | `stdio` | `stdio` 或 `http`。 |
| `addr` | `127.0.0.1:3430` | HTTP 监听地址。 |
| `path` | `/mcp` | Streamable HTTP 路径。 |
| `bearer_token` | 空 | HTTP Bearer Token。非本机监听时必须设置。 |
| `request_timeout` | `45s` | 单次 MCP 工具调用上限。 |
| `provider_timeout` | `15s` | 单个 provider 请求上限。 |
| `state_file` | `off` | 非敏感 key telemetry 和 24 小时统计的状态文件。 |

配置文件使用绝对路径加载时，相对 `state_file` 会相对配置文件目录解析；直接从当前目录读取 `config.yaml` 时，相对路径相对当前工作目录。

### network

`proxy` 支持：

- `auto`：环境代理、Windows 系统代理，再直连。
- `direct`：不使用代理。
- `http://host:port`：使用指定 HTTP 代理。

项目不支持 SOCKS URL。需要 SOCKS 时应使用本地 HTTP/mixed 代理端口。

### routing

- `policy`：`adaptive`、`ordered`、`round_robin`、`fastest`、`cheapest`。
- `search_strategy`：`single`、`hedged`、`fused`、`auto`。
- `search_order` / `image_search_order` / `fetch_order`：provider 顺序。默认 `search_order` 包含 `keenable`、`tavily`、`doubao`、`firecrawl`、`zhihu_global`、`yuanbao`、`jina`、`exa`、`you`、`searxng`、`duck`；也可显式加入 `zhihu`。`image_search_order` 可选（留空自动沿用 `search_order`），支持 `tavily`、`firecrawl`、`doubao`、`searxng`、`duck`（也可用 `WEB_SEARCH_MCP_IMAGE_SEARCH_ORDER` 覆盖）。`fetch_order` 支持 `keenable`、`tavily`、`firecrawl`、`jina`、`local`。
- `search_cache_ttl`：搜索缓存 TTL；工具参数 `no_cache=true` 可以绕过。
- `adaptive_hedge`、`hedge_delay`、`fusion_grace`：竞速和融合策略的延迟参数。
- `query_hints`：默认 `true`，自动解析中英文 `site:`、时间词、语言（`zh`/`en`/`mixed`）与意图；在 `adaptive` 策略下中文查询会优先加权 `zhihu_global`，英文代码/学术查询优先加权 `keenable`/`tavily`/`exa`。
- `chinese_weights`：可选中文通用查询权重分流表（如 `yuanbao: 50`、`zhihu_global: 50`）。启用后对中文通用查询按平滑加权轮询（SWRR）置顶首选并保留其余健康权重源作为次选兜底，自动跳过熔断或月限额耗尽的源；不覆盖显式 `provider`、海外域名锁、代码文档/学术查询以及决策模型选中的 `zhihu` 站内社区查询。
- `decision_router`：可选外置三层决策模型路由（默认关闭）。支持 `protocol: systemone`（`POST /v1/systemone`，如 `drex-latest`）、`protocol: gemini`（`POST /v1beta/decisions`，如 `gemini-decision-1`，直连 `generativelanguage.googleapis.com` 时自动使用 `x-goog-api-key`）与 `protocol: openai`（`POST /v1/chat/completions` JSON 输出，附带可选 Query 改写）；支持可选跨协议 `fallback` 备选模型、主模型连续故障冷却（`primary_failure_threshold` / `primary_cooldown`，带单飞半开恢复；不把调用方取消或 400/422 计为主故障）、回环地址直连免代理、硬超时静默回退本地规则、决策结果缓存、并在配置了知乎 Key 时按需自动调动 `zhihu` 站内搜索。**注意**：开启后，未命中缓存且未显式指定 `provider`/`site:` 的查询文本会发送至配置的 `base_url`（不携带搜索引擎 API Key），可能触发 `fused` 策略、补全隐含 `time_range` 或改写查询词（经长度、控制字符与过滤符校验，不破坏原有过滤条件），并产生对应模型调用的额外延迟与费用；保持默认关闭即可完全避免。`providers_status` 输出的 `base_url` / `fallback_base_url` 会自动剥离 userinfo 与 query 凭据。

### fetch

- `default_max_chars`：`web_fetch` 默认返回字符数。
- `max_chars_limit`：单次硬上限。
- `cache_ttl` / `cache_max_entries`：抓取缓存设置。
- `allow_private_urls`：默认 `false`。只有在明确的内网部署场景才开启；开启后会放宽本地 SSRF 防护。

### providers

Keenable 和 Tavily 都支持：

- `api_keys`：多 Key 列表。
- `key_strategy`：`smart`、`least_used`、`round_robin`、`ordered`。
- `base_url`：API 地址。
- 额度刷新和冷却设置在 `providers.quota_refresh_interval`、`providers.cooldown_max`。

Key 不应写入 Git。仓库的 `.gitignore` 已忽略本地配置和状态文件；生产环境优先使用环境变量或受限权限的配置文件。

### 知乎开放平台（`zhihu` / `zhihu_global`）

在 <https://developer.zhihu.com/profile> 登录并生成 Access Secret 后配置：

```yaml
providers:
  zhihu:
    enabled: true
    access_secret: "your_access_secret"   # 单个；多个用 access_secrets 列表（也兼容 api_keys 字段）
    key_strategy: smart                   # smart | least_used | round_robin | ordered
    base_url: https://developer.zhihu.com
    search_db: all                        # 仅 global_search：all | realtime | static
```

- `zhihu`：调用 `GET /api/v1/content/zhihu_search`，返回知乎站内问题/回答/文章，`Count` 最多 10 条；站内接口不支持域名/时间参数，程序会在本地按 `allowed_domains` / `recency_days` 等过滤。
- `zhihu_global`：调用 `GET /api/v1/content/global_search`，返回全网结果，`Count` 最多 20 条；支持 `host` / `publish_time` 过滤和 `all` / `realtime` / `static` 索引库。
- 请求自动携带 `Authorization: Bearer <Access Secret>` 与秒级 `X-Request-Timestamp`，无需手写签名。状态文件和日志不保存明文 Secret。
- `GET /api/v1/quota?APIIDs=zhihu_search`（或 `global_search`）用于同步当日免费剩余额度；该接口本身不消耗业务额度，每日额度按北京时间 00:00 重置。该额度只代表免费额度：同步后用于状态展示与路由加权，免费额度用完后不会直接禁用 Secret（账号有付费余额时仍可调用；余额不足时 API 返回 `30002`，程序按 402 触发冷却）。
- 默认 `search_order` 为 `keenable, tavily, zhihu_global`；如果你的 `config.yaml` 显式写了 `search_order`，需要自行把 `zhihu_global` 加进去才会参与自动路由。`zhihu_global` 默认单价 5 元/千次，`zhihu` 站内搜索 20 元/千次，所以站内搜索默认不在自动路由链中；可用工具参数 `provider: "zhihu"` 调用，或把它手动加入 `search_order`（如放在 `zhihu_global` 之后）。免费额度用完后按实际成功调用次数计费，详情以开放平台价格页为准。

### Jina / Yuanbao / Doubao / Exa / You.com / SearXNG / DuckDuckGo

- `doubao` 使用火山引擎**豆包搜索 Custom 版**（`POST https://open.feedcoopapi.com/search_api/web_search`，`Authorization: Bearer <DOUBAO_API_KEY>`；需在豆包搜索控制台生成 API Key，非火山方舟 Ark Key）。支持 `count`（1–50，默认 10）、`allowed_domains`（最多 20 个）、`blocked_domains`（最多 5 个）与 `time_range`/`recency_days`；查询上限 100 个 Unicode 字符，摘要优先取 `Summary → Snippet → Content`。支持可选 `monthly_limit`（每把 Key 按北京时间自然月计数的本地硬限额，`0` 不限制；搜索与搜图共用，超限自动标记 `exhausted` 并 failover）。
- `yuanbao` 使用腾讯云元宝搜索 **APIKEY 接入模式**（`POST https://api.wsa.cloud.tencent.com/SearchPro`，`Authorization: Bearer <YUANBAO_API_KEY>`，非 TC3 AK/SK）。支持 `version_id`（`""` / `general` / `flagship`）与 `switch`（`open_summary` / `close_summary`）；上游 `Cnt` 仅支持 10/20/30/40/50 档位（本地自动按 `count` 二次截断），`Freshness` 自动限制在官方 `d1–d30` / `m1–m12` / `y1–y5` 范围内，默认不拉取整篇正文（仅返回摘要/截断正文）；单次最多 20 个域名，不支持同时设置 `allowed_domains` 与 `blocked_domains`。支持可选 `monthly_limit`（每把 Key 按北京时间自然月计数的本地硬限额，`0` 不限制）。
- `jina` 使用 Jina Search 和 Reader API；Search 与 Reader 均需配置 `JINA_API_KEY` / `JINA_API_KEYS`（支持 `providers.jina.api_keys` 多 Key 轮询池，并兼容旧单字段 `api_key`），Reader 适合 JS/PDF/清洁 Markdown。`exa`、`you` 需要 API Key；`duck` 使用无需 Key 的非官方 HTML 搜索接口。
- `searxng` 面向自建 SearXNG 实例，默认 `enabled: false`（需在配置文件设 `enabled: true` 或设环境变量 `SEARXNG_ENABLED=true`）。**前置条件**：必须在 SearXNG 的 `settings.yml` 中把 `json` 加入 `search.formats`，否则 `/search?format=json` 会返回 HTTP 403。`engines` 保留原始大小写；`web_search` 仅拉取第 1 页并在上游发送 `site:`/`-site:` 及本地兜底过滤。

## 2. 环境变量

命令行和环境变量可以覆盖配置文件。常用变量：

```text
WEB_SEARCH_MCP_CONFIG
KEENABLE_API_KEY / KEENABLE_API_KEYS
TAVILY_API_KEY / TAVILY_API_KEYS
KEENABLE_BASE_URL
TAVILY_BASE_URL
ZHIHU_ACCESS_SECRET / ZHIHU_ACCESS_SECRETS
ZHIHU_BASE_URL
ZHIHU_KEY_STRATEGY
ZHIHU_SEARCH_DB
KEENABLE_KEY_STRATEGY
TAVILY_KEY_STRATEGY
KEENABLE_ALLOW_PUBLIC
WEB_SEARCH_MCP_PROXY
WEB_SEARCH_MCP_TRANSPORT
WEB_SEARCH_MCP_ADDR
WEB_SEARCH_MCP_PATH
WEB_SEARCH_MCP_BEARER_TOKEN
WEB_SEARCH_MCP_STATE_FILE
WEB_SEARCH_MCP_SEARCH_ORDER
WEB_SEARCH_MCP_FETCH_ORDER
WEB_SEARCH_MCP_POLICY
WEB_SEARCH_MCP_SEARCH_STRATEGY
WEB_SEARCH_MCP_DECISION_ENABLED
WEB_SEARCH_MCP_DECISION_PROTOCOL
WEB_SEARCH_MCP_DECISION_BASE_URL
WEB_SEARCH_MCP_DECISION_API_KEY
WEB_SEARCH_MCP_DECISION_MODEL
WEB_SEARCH_MCP_DECISION_TIMEOUT
WEB_SEARCH_MCP_DECISION_FALLBACK_PROTOCOL
WEB_SEARCH_MCP_DECISION_FALLBACK_BASE_URL
WEB_SEARCH_MCP_DECISION_FALLBACK_API_KEY
WEB_SEARCH_MCP_DECISION_FALLBACK_MODEL
WEB_SEARCH_MCP_DECISION_FALLBACK_TIMEOUT
JINA_API_KEY / JINA_API_KEYS
JINA_KEY_STRATEGY
JINA_SEARCH_BASE_URL
JINA_READER_BASE_URL
FIRECRAWL_API_KEY / FIRECRAWL_API_KEYS
FIRECRAWL_BASE_URL
FIRECRAWL_KEY_STRATEGY
SEARXNG_ENABLED
SEARXNG_BASE_URL
SEARXNG_CATEGORIES
SEARXNG_ENGINES
SEARXNG_LANGUAGE
SEARXNG_SAFESEARCH
YUANBAO_API_KEY / YUANBAO_API_KEYS
YUANBAO_BASE_URL
YUANBAO_KEY_STRATEGY
YUANBAO_VERSION_ID
YUANBAO_SWITCH
YUANBAO_MONTHLY_LIMIT
DOUBAO_API_KEY / DOUBAO_API_KEYS
DOUBAO_BASE_URL
DOUBAO_KEY_STRATEGY
DOUBAO_MONTHLY_LIMIT
```

多个 Key 可以使用逗号、换行或分号分隔。

## 3. 启动与诊断

```sh
# stdio
web-search-mcp --config /path/to/config.yaml

# HTTP
web-search-mcp --config /path/to/config.yaml \
  --transport http --addr 127.0.0.1:3430 --path /mcp

# 只检查配置并输出脱敏状态
web-search-mcp --config /path/to/config.yaml --check

# 检查配置并刷新 provider 额度
web-search-mcp --config /path/to/config.yaml --check --sync-quota

# 查看版本
web-search-mcp --version
```

stdio 模式的 stdout 专用于 MCP JSON-RPC，日志写入 stderr。不要把调试日志重定向到 stdout。

## 4. MCP 客户端

不同客户端的字段名略有差异，但 stdio 的核心配置都是可执行文件和参数：

```json
{
  "mcpServers": {
    "web-search-mcp": {
      "command": "/absolute/path/web-search-mcp",
      "args": ["--config", "/absolute/path/config.yaml"]
    }
  }
}
```

Windows 示例：

```json
{
  "mcpServers": {
    "web-search-mcp": {
      "command": "C:/tools/web-search-mcp.exe",
      "args": ["--config", "C:/tools/config.yaml"]
    }
  }
}
```

也可以把 Key 放在客户端的 `env` 中，而不是 YAML：

```json
{
  "mcpServers": {
    "web-search-mcp": {
      "command": "/absolute/path/web-search-mcp",
      "args": ["--config", "/absolute/path/config.yaml"],
      "env": {
        "TAVILY_API_KEY": "tvly-your-key"
      }
    }
  }
}
```

HTTP 模式的 MCP endpoint 是：

```text
http://127.0.0.1:3430/mcp
```

如果设置了 `bearer_token`，客户端请求必须带：

```text
Authorization: Bearer <token>
```

HTTP 服务如果需要被其他机器访问，应同时配置 Bearer Token、TLS 和反向代理，不要直接把未认证的服务绑定到公网地址。

## 5. 暴露的工具

- `web_search`：搜索，支持 provider（`keenable`、`tavily`、`doubao`、`firecrawl`、`zhihu`、`zhihu_global`、`yuanbao`、`jina`、`exa`、`you`、`searxng`、`duck`）、策略、时间范围、域名过滤、`search_context_size` 和 explain。
- `image_search`：图片搜索，默认沿用当前 `web_search` 路由顺序（如 `tavily` → `duck` 自动故障转移），也支持显式 `provider`（`tavily` / `duck`）、`region` 与 `safe_search`。
- `web_fetch`：抓取正文，支持 provider、分页 offset、最大字符数和 `explain`（输出 Routing-Trace）。
- `web_read`：按 BM25 选择章节，使用 `content_id` 继续读取。
- `web_fetch` / `web_read`：可通过 `provider: firecrawl` 使用 Firecrawl v2 Scrape（需 `FIRECRAWL_API_KEY`）。
- `providers_status`：查看脱敏的 provider、Key pool、缓存、熔断、P50/P90 和额度状态；支持 `provider` 过滤与 `verbose: true` 完整输出，默认 compact 模式会省略零流量 closed 统计并折叠大 Key 池。

## 6. 安全边界

- 状态文件只保存 Key 哈希、掩码、额度和性能数据，不保存原始 Key；`providers_status` 与启动日志会对代理地址、决策路由与各 provider 的 `base_url` 剥离 userinfo 与 query 凭据。
- HTTP 模式监听非回环地址（如 `0.0.0.0`）时强制要求配置 `server.bearer_token`，否则拒绝启动。
- 本地抓取默认拒绝 localhost、内网、链路本地、metadata 和 Clash Fake-IP `198.18.0.0/15` 地址：直连模式下在 `DialContext` 执行严格公网 IP Pinning；代理模式下也会在请求前拒绝 Fake-IP 与其他非公网 DNS 结果（代理侧分流/DNS rebinding 仍依赖代理自身的出站 ACL），如确需访问私有地址必须显式配置 `allow_private_urls=true`。
- `allow_private_urls=true` 会放宽本地抓取保护，应只在受控环境使用。
- 不要把真实查询、Authorization、API Key 或状态文件提交到 benchmark 和 issue。
- `routing.decision_router` 默认关闭；启用时会把查询文本发送到你配置的外部决策模型端点（可能产生模型费用并受其隐私策略约束），且 `decision_router.api_key` 不会写入状态文件或 `providers_status` 输出。


### `search_context_size`

`web_search` accepts `low`, `medium`, or `high` as a local output budget. It truncates returned snippets to approximately 600, 1500, or 3000 Unicode characters respectively; when omitted, the default is `medium` (about 1500 Unicode characters). It does not change upstream provider ranking or request semantics. `count` remains the result-count control.
