# AGENTS.md

本文件给接手仓库的人/AI 一份最短索引与硬约束，不复述 README。`cli/AGENTS.md` 只在 `cli/` 子树生效，其余目录以本文件为准。

## 1. 项目速览

- Go 单仓库，模块 `github.com/Tencent/WeKnora`，Go 1.26（见 `go.mod`）；入口 `cmd/server`。
- 主要目录：
  - `internal/config/`：配置结构、默认值、环境变量覆盖。
  - `internal/router/`、`internal/handler/`：HTTP 路由与处理器。
  - `internal/application/`：业务编排与仓储。
  - `internal/infrastructure/`：外部依赖（模型、向量库、decider 等）。
  - `internal/agent/`：Agent 工具链；`internal/mcpserver/`：MCP 端点与工具。
  - `migrations/{versioned,sqlite,mysql,paradedb}/`：迁移脚本。
  - `frontend/`、`docreader/`、`mcp-server/`：独立子项目，后端改动一般不需要动。
- 配置由 `config/config.yaml` 加载；最小模板见 `config/config.example.yaml`。数据库/Redis/模型等运行期参数来自 `.env`（参考 `.env.example`），不在 yaml 里。

## 2. weknora-mcts 改造地图

| 路径 | 职责 |
|---|---|
| `internal/application/service/mcts/` | 搜索主体：UCT、候选源（7 类）、剪枝、预算、确定性模拟；无 HTTP 面 |
| `internal/infrastructure/decider/` | 粗筛闸门：sidecar 生命周期、协议客户端、分带、翻译缓存、判定与抽样、熔断 |
| `internal/application/service/inference*.go` | 编排、写回、正文块、facts、任务与 cron 调度 |
| `internal/types/interfaces/inference.go` | `InferenceService` / 仓储接口 |
| `internal/agent/tools/wiki_first*.go` | wiki-first 工具调度（装饰器、五态判定、race） |
| `internal/mcpserver/` | MCP 端点、合并 `search`、`search_knowledge` 的 rerank |
| `migrations/` | 迁移成对维护：`versioned` 与 `sqlite` 同号段对应（137↔53、138↔54、139↔55、140↔56、141↔57、142↔58） |

当前完成度与欠账写在方案文档 0.0/0.1 节，不要凭记忆判断；配置预设、影子模式、Neo4j 推断边镜像与多跳、审计重试、翻译缓存 L2、推断 outbox、wiki-first 收尾项以代码为准。

## 3. 默认关闭的能力

下列开关默认关闭，未显式打开时行为必须与改造前一致：

- `decider.enabled=false`：闸门完全不参与，所有候选 `band=bypass`。
- `mcts.enabled=false`：不产生推断边；`gate/judge` 配置只在 `mcts.enabled` 与 `decider.enabled` 同时开启时才有意义。
- `mcts.preset` 为空：按 `assist` 展开（`DefaultMCTSPreset`），即开启 MCTS + decider gate + Wiki 优先；`off` 与任何开启项并存会启动报错并列出冲突键，`shadow`/`assist`/`full` 会展开一组开关，显式单项值仍优先。
- `mcts.expand_enabled=false`：检索侧不展开 `INFER_EXPAND`。
- `mcts.neo4j_mirror_enabled=false`：不向 Neo4j 镜像推断边；`mcts.mirror_expand_hops=1` 时镜像查询与旧版逐字一致，0 或 >3 启动报错。
- `mcts.trigger_on_ingest=false`、`mcts.periodic_enabled=false`：不自动/定时跑推断；outbox worker 随 `mcts.enabled` 启停。
- `mcts.judge.audit_retry_max=0`：审计失败落 `pending` 但不自动重试。
- `mcts.gate.translate_cache_version=v1`：翻译缓存保持旧键 + 进程内 L1，不启用 L2。
- `wiki_first.enabled=false`：Agent 装饰器不挂载、MCP 不走向量外的 wiki 车道、`grep_chunks` 不附 wiki 建议。
- `mcp.search_rerank_enabled=false`：MCP 检索结果不重排；`search_rerank_endpoints` 为空表示打开后全量生效。
- `mcts.gate.shadow_mode=false`、`mcts.gate.audit_breaker_enabled=false`：影子标定与漏判熔断不启用。

## 4. 硬约束

- Wiki 检索必须发生在**工具调度层**；禁止在 chunk 排序/召回阶段加 wiki 权重。
- 闸门、判定与 wiki-first 的测试用 `httptest` 本地假服务，不依赖真实模型、sidecar 进程或外部网络。
- 闸门关闭或不可用时，输出必须与没有闸门时完全一致；新增分支先保证这条。
- 翻译缓存 v1 是**进程内 TTL 缓存**，不是 Redis；v2 才走 `decider_cache_entries` L2（L1→L2→模型）。不要把 v1 改成共享缓存。
- 审计失败不要直接丢弃：落 `audit_status=pending` + `retry_count` / `next_retry_at`，由下一次 run 先重审；`passed`/`failed` 不落库。
- outbox 的 `skipped(soft_deleted)` 必须与 KB 软删除在同一事务写入；`dedupe_key` 只对 active 状态去重。
- 镜像层只在 `mirror=true` / `inferred=true` 内扩展，不建原生→镜像桥边，不做跨层混排。
- MCP rerank 缓存是容量上限 + 过期优先淘汰，**不是 LRU**，也没有主动失效；文档按现状描述。
- 新增/修改配置键时，必须同步 `internal/config` 结构、默认值、`config/config.yaml`、`config/config.example.yaml`。
- 迁移必须同时提供 `versioned` 与 `sqlite` 的 up/down，并保持号段对应。
- 修改检索/推理行为后，同步中/英文 README 的 MCTS 状态表和方案文档 0.1 节（日/韩 README 已停止维护）。
- 不要修改 `third_party/anydoc-go` 的替换目标；`go build ./...` 依赖它。

## 5. 构建与测试（本机没有 Go）

统一用容器，镜像已在本机：`golang:1.26-bookworm`。不要重新拉镜像；挂载整个仓库（`third_party` 与 `docs` 包都必须存在）。

```powershell
# 全量编译
docker run --rm -v "d:/weknora/WeKnora:/src" -w /src golang:1.26-bookworm go build ./...

# 受影响包测试（示例）
docker run --rm -v "d:/weknora/WeKnora:/src" -w /src golang:1.26-bookworm `
  go test ./internal/infrastructure/decider/... ./internal/application/service/mcts/... ./internal/mcpserver/...
```

- 首次构建会下载模块；可加 `-v weknora-go-cache:/go/pkg/mod` 复用缓存，并设 `-e GOPROXY=https://goproxy.cn,direct`。
- 并发构建多时加 `-e GOGC=40`、`go build -p 2`，避免与共享容器互相抢内存。
- `make build` / `make test` 假定宿主机有 Go，本机不可用。
- 提交前至少跑全量编译 + 改动包测试；涉及 decider/mcts 时再跑 `-race`。

## 6. 文档入口

- `README_CN.md` / `README.md`：功能状态表与实践约束，两份需同步（`README_JA.md` / `README_KO.md` 已停止维护）。
- `../2026-11-18/mcts-knowledge-inference/outputs/MCTS知识推断层改造方案.md`：设计与实现现状（0.0 过程记录、0.1 实现现状最常用）。
- `../2026-11-19/mcts-gap-audit/outputs/未完成项清单.md`：与文档不一致项、未完成项。
- `docs/README.md`、`docs/swagger.yaml`：API 与 Swagger；`make docs` 重新生成。
- `config/config.example.yaml`：最小可运行配置 + 本次改造段落说明。
