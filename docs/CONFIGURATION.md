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

至少需要配置一个启用的搜索 provider。Keenable、Tavily、Exa、You.com 需要 API Key（可以写在 YAML 中，也可以通过环境变量注入）；DuckDuckGo 不需要 Key（默认启用）。没有任何可用 provider 时，搜索会返回“没有配置搜索 provider”。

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
- `search_order` / `fetch_order`：provider 顺序。`search_order` 支持 `keenable`、`tavily`、`exa`、`you`、`duck`；`fetch_order` 支持 `keenable`、`tavily`、`local`。
- `search_cache_ttl`：搜索缓存 TTL；工具参数 `no_cache=true` 可以绕过。
- `adaptive_hedge`、`hedge_delay`、`fusion_grace`：竞速和融合策略的延迟参数。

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

### Exa / You.com / DuckDuckGo

```yaml
providers:
  exa:
    enabled: true
    api_keys: ["exa-your-key"]
    key_strategy: smart
    base_url: https://api.exa.ai
    search_type: auto       # auto（推荐）| lite | deep-lite | deep；也兼容旧类型
  you:
    enabled: true
    api_keys: ["you-your-key"]   # 也可用 YDC_API_KEY / YOU_API_KEY
    key_strategy: smart
    base_url: https://ydc-index.io
    country: ""             # 可选，如 US、CN、HK
    language: ""            # 可选，如 EN、ZH-HANS
    safe_search: moderate   # off | moderate | strict
  duck:
    enabled: true
    base_url: https://html.duckduckgo.com/html/
    region: ""              # 可选，如 us-en、cn-zh
    safe_search: moderate   # off | moderate | strict
    user_agent: ""          # 留空使用默认浏览器 UA
```

- `exa`：调用 `POST /search`，使用 `Authorization: Bearer <key>`；支持域名/发布时间过滤并请求 `highlights` 作为摘要。
- `you`：调用 `POST /v1/search`，使用 `X-API-Key`；支持 `freshness`、`country`、`language`、域名过滤和 `safesearch`。You.com 不允许同时发送 include/exclude 域名，程序会发送 include 列表并在本地过滤 exclude 列表。
- `duck`：无需 Key，解析 `html.duckduckgo.com/html/` 的无 JS 结果页；这是非官方接口，可能被限流或返回人机校验，生产环境建议配置 `exa`/`you` 等有 Key 的 provider。它支持 `region`、`safe_search` 和 `user_agent`。
- 三个 provider 都是搜索 provider，不参与 `web_fetch` 抓取链。

## 2. 环境变量

命令行和环境变量可以覆盖配置文件。常用变量：

```text
WEB_SEARCH_MCP_CONFIG
KEENABLE_API_KEY / KEENABLE_API_KEYS
TAVILY_API_KEY / TAVILY_API_KEYS
EXA_API_KEY / EXA_API_KEYS
YOU_API_KEY / YOU_API_KEYS
YDC_API_KEY / YDC_API_KEYS
KEENABLE_BASE_URL
TAVILY_BASE_URL
EXA_BASE_URL
YOU_BASE_URL
DUCK_BASE_URL
KEENABLE_KEY_STRATEGY
TAVILY_KEY_STRATEGY
EXA_KEY_STRATEGY
YOU_KEY_STRATEGY
EXA_SEARCH_TYPE
YOU_COUNTRY
YOU_LANGUAGE
YOU_SAFE_SEARCH
DUCK_REGION
DUCK_SAFE_SEARCH
DUCK_USER_AGENT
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

- `web_search`：搜索，支持 provider（`keenable`、`tavily`、`exa`、`you`、`duck`）、策略、时间范围、域名过滤和 explain。
- `web_fetch`：抓取正文，支持 provider、分页 offset 和最大字符数。
- `web_read`：按 BM25 选择章节，使用 `content_id` 继续读取。
- `providers_status`：查看脱敏的 provider、Key pool、缓存、熔断、P50/P90 和额度状态。

## 6. 安全边界

- 状态文件只保存 Key 哈希、掩码、额度和性能数据，不保存原始 Key。
- 默认拒绝 localhost、内网、链路本地和 metadata 地址。
- `allow_private_urls=true` 会放宽本地抓取保护，应只在受控环境使用。
- 不要把真实查询、Authorization、API Key 或状态文件提交到 benchmark 和 issue。
