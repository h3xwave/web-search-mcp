# Web Search MCP 任务清单

本清单按“先可用发布，再内部演进，最后扩展能力”的顺序维护。每项完成后应有代码、测试或文档证据，不以 README 声明代替验收。

## P0：可用发布

- [x] Go 质量门禁：gofmt、go vet、go test -race。
- [x] CLI 错误路径收敛到单一 `run() error` 出口。
- [x] 配置与 MCP 客户端安装文档。
  - [x] stdio 配置（Windows、Linux、macOS）。
  - [x] Streamable HTTP、Bearer Token、反向代理边界。
  - [x] API Key、代理、状态文件和 `--check` 说明。
- [x] 跨平台构建矩阵：Windows/Linux/macOS，amd64/arm64。
- [x] Tag Release：归档文件、SHA-256 校验和、版本号和升级说明。
- [x] 无真实 API Key 的 MCP 协议 smoke test，以及 Keenable/Tavily HTTP contract fixture。

## P1：稳定性与可维护性

- [x] 将 Router 拆为 SearchCoordinator、FetchCoordinator、ProviderRegistry、Cache、Telemetry 和 StateStore。
- [x] 用 Provider Registry 和 capability metadata 替代 provider 名称硬编码。
- [x] 统一 typed provider error：retryable、scope、status、retry-after。
- [x] 状态文件增加版本校验、损坏文件备份和跨进程锁。
- [x] 缓存增加字节上限和总内存预算。
- [x] 为代理、redirect、SSRF、keypool 并发和状态恢复补集成测试。
- [x] 增加 request ID、deadline 和脱敏 provider attempt trace。

## P2：产品扩展

- [ ] 增加至少一个稳定的 keyless provider，并明确配额/隐私边界。
- [ ] 可选浏览器渲染，用于 JavaScript 页面。
- [ ] DSH bundle/UI 适配层，与 standalone MCP 核心解耦。
- [ ] vertical search、research pack 和可复现 20/30-query benchmark。
- [ ] 发布兼容矩阵、性能基线和故障记录。

## 当前完成度（以代码、测试和 CI 证据为准）

- P0：6/6 项已完成（文档、六平台构建、`v0.3.0` Tag Release 实测发布、无真实 Key 的 HTTP MCP smoke）。
- P1：7/7 项已完成（Coordinator 边界、Provider Registry、typed provider error、状态文件恢复与跨进程锁、共享缓存字节预算、网络/keypool 集成测试、request ID 与脱敏 trace）。
- P2：0/5 项已完成（已内置 `exa`/`you`/`zhihu`/`zhihu_global`/`duck` 与按活跃路由链自动故障转移的 `image_search`，但 `duck` 属非官方易限流接口，暂不计入稳定的 keyless provider）。
- 总计：13/18 项完成，5 项仍待实现。

## 当前执行顺序

1. P0 配置文档与跨平台 Release workflow。
2. P0 MCP/provider smoke 与发布验收。
3. P1 Router 拆分和 typed errors。
4. P1 状态、缓存、代理/SSRF 稳定性。
5. P2 产品扩展。

## 约束

- 不把 API Key 写入仓库、日志、状态文件或 benchmark 原始输出。
- HTTP 非本机监听必须启用 Bearer Token，并在部署层配置 TLS/反向代理。
- 不用 keyless 服务的单次成功证明长期可用性。
- standalone MCP 与 DSH 集成保持独立，避免在核心 Router 中引入宿主专属依赖。
