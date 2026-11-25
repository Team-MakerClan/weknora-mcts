# MSTC 知识库系统

<p align="center">
  <img src="docs/assets/flower-cat.png" alt="flower-cat logo" width="104">
</p>

<p align="center"><sub>代号 <strong>flower-cat</strong></sub></p>

[English](./README.md) · **简体中文**

**MSTC 是基于腾讯开源 [WeKnora](https://github.com/Tencent/WeKnora) 的改版，感谢并致敬原项目及其贡献者。** 本系统面向私有化部署，提供文档解析、知识库管理、语义检索、带引用问答、Wiki 整理、多用户与空间管理等能力。模型服务由部署方自行配置，业务数据保存在部署方自己的环境中。

本文档面向收到完整部署包的使用人员，说明如何配置、启动、验证、使用和升级系统。无需克隆其他仓库。

源码仓库：[Team-MakerClan/weknora-mcts](https://github.com/Team-MakerClan/weknora-mcts)。

## 技术架构与 MSTC 核心

**MSTC 是本次分发版本名称；其核心增强是基于 MCTS（Monte Carlo Tree Search，蒙特卡洛树搜索）的知识推断层。** 它不改变对话模型或向量模型的基本职责，而是在已有文档、Wiki 和检索链路之上，增加“候选关系发现 → 搜索 → 粗筛 → 终审 → 推断边落库 → 检索增强”的可开关流程。当前默认使用 `assist` 预设开启。

### 技术分层

| 层级 | 主要职责 | 当前实现 |
| --- | --- | --- |
| 交互层 | 登录、空间与权限、模型设置、知识库、会话、Wiki 和系统管理 | Vue 3、TypeScript、Vite；Compose 部署由 Nginx 提供页面和反向代理，单应用完整镜像由 Go 服务直接提供页面 |
| API 与接入层 | REST API、认证鉴权、请求路由、MCP/Agent 等接入 | Go、Gin；路由与处理器位于 `internal/router`、`internal/handler` |
| 应用服务层 | 文档、知识库、检索问答、模型管理、Wiki、任务与推断流程编排 | `internal/application/service`；会话采用插件化 chat pipeline |
| MCTS 推断层 | 候选边生成、UCT 搜索、预算控制、decider 粗筛、LLM 终审、推断边写入 | `internal/application/service/mcts`、`inference*.go`、`internal/infrastructure/decider` |
| 任务与集成层 | 异步任务、去重、重试、周期巡检、文档解析和外部模型调用 | Redis/Asynq、推断 outbox、DocReader gRPC、模型 provider 适配 |
| 数据与基础设施层 | 业务数据、向量/检索索引、文件、图谱镜像和依赖装配 | PostgreSQL、本地或对象存储、可选 Neo4j；repository 位于 `internal/application/repository`，依赖装配位于 `internal/container` |

### 基础检索与 Wiki 流程

1. 文档进入 DocReader，完成格式解析、文本与图片等内容提取。
2. 内容经过分块、Embedding 向量化和索引，形成可检索的知识片段。
3. 提问时执行向量/全文等召回，可按配置进行 Rerank，再把上下文交给对话模型生成带引用的回答。
4. Wiki 流程把资料组织为页面，并保留页面与来源内容的关联。

这条基础链路可以独立使用。MCTS 推断层不是启动系统或完成普通问答的前提。

### MCTS 在这里解决什么问题

跨文档资料之间往往存在未被显式写出的关系，例如两页讨论同一实体、一个页面缺少交叉引用、多个片段共同支持同一主题。逐条让大模型判断所有组合成本很高，固定宽度搜索又难以把预算集中到最有希望的分支。

MCTS 的作用是：**在有限深度、分支和模型调用预算内，搜索更值得终审的 Wiki 页面关系组合。** 它不是聊天模型，不直接生成最终问答，也不替代向量检索。

- **状态**：以一个锚点页面为起点，当前已经假设接受的一组关系边。
- **动作**：加入一条候选边，或者停止继续扩展。
- **选择**：通过 UCT 在已有高分分支和未充分探索分支之间平衡。
- **扩展与模拟**：扩展候选边，并用确定性贪心与叶子候选评分估计分支价值。
- **回传**：把模拟价值沿搜索路径回传，更新节点访问次数和价值。
- **输出**：带来源、证据、分数、审计状态和运行记录的候选/推断关系，而不是一段无来源的自然语言结论。

候选来源包括缺失交叉引用、孤立页面、图邻居、片段共现、同文档关系、标题语义相似和目录分类关系。搜索主体只依赖只读事实接口，不直接依赖 PostgreSQL 或 Neo4j，便于控制边界和测试。

### 完整推断链路

```text
Wiki 页面与来源引用
        ↓
手动运行 / 文档入库触发 / 周期巡检（由开关决定）
        ↓
推断 outbox → Redis/Asynq 的 mcts:infer 任务
        ↓
锚点选择与多来源候选边生成
        ↓
MCTS：选择 → 扩展 → 模拟 → 回传
        ↓
OpenDecider-nano 粗筛（drop / borderline / keep / bypass）
        ↓
LLM judge 根据证据进行结构化终审
        ↓
满足写入和审计条件的推断边及运行记录落库
        ↓
Wiki 优先检索 / INFER_EXPAND / 可选 Neo4j 图谱镜像
```

任务层使用稳定的每知识库 TaskID 防止重复投递，并通过 outbox 的租约、重试和终态记录保证异常后的可恢复性。推断运行、候选和已应用关系分开记录，便于审计和排查。

### 粗筛、终审与降级

- **decider 粗筛**：由独立的 OpenDecider-nano sidecar 提供，批量给候选状态打分并分档，目标是减少昂贵的 LLM 终审调用。它不是普通的对话模型、Embedding 模型或 Rerank 模型。
- **LLM 终审**：读取候选关系及证据，输出结构化分数和理由。可显式设置 `mcts.judge.model`；留空时走空间可用对话模型的选择逻辑。
- **预算与安全边界**：默认搜索深度为 3、每端点分支为 6、候选上限为 500、单轮墙上时间预算为 20 秒；另有 gate/judge 调用次数、每页推断边数量和推断边占比限制。
- **fail-open 降级**：decider 进程、健康检查或评分失败时，候选进入 `bypass`，由 LLM 路径继续处理，而不是让主服务直接不可用。`decider.required=true` 时才把启动依赖提升为硬要求。

**新构建的应用镜像已内置 `opendecider` 可执行程序和 HTTP serve 依赖；模型权重不写入镜像，而是在首次启动时自动下载。** 默认 `assist` 会由主进程执行 `opendecider serve --model manjunathshiva/opendecider-nano`，完成权重加载、健康检查和真实推理探测后才进入 `ready`。旧镜像没有该程序，必须使用更新后的源码重新构建，例如 `docker compose up -d --build app`。

默认无需手工安装 decider，相关镜像和目录如下：

- **国内下载源**：构建 Python 依赖默认使用清华 PyPI 镜像 `https://pypi.tuna.tsinghua.edu.cn/simple`；启动时权重默认通过 `https://hf-mirror.com` 下载。可在 `.env` 中通过 `PIP_INDEX_ARG`、`OPENDECIDER_VERSION_ARG` 和 `HF_ENDPOINT` 调整。
- **权重存放目录**：容器内缓存主目录为 `/data/models/opendecider`，Hugging Face 实际缓存目录为 **`/data/models/opendecider/hub`**；nano 权重通常位于其下的 `models--manjunathshiva--opendecider-nano/`。对应 `.env` 键为 `HF_HOME` 和 `HF_HUB_CACHE`，一般保持默认即可。
- **持久化与首次等待**：Compose 将该目录挂载为命名卷 `decider-models`。首次下载约 0.8 GB，`decider.boot_timeout` 默认放宽为 `30m`；后续启动直接复用缓存，无需重新下载。重建容器不会清除该卷，但执行 `docker compose down -v` 或手动删除卷会删除权重。
- **连接已有服务（可选）**：不使用内置进程时，设置 `decider.manage_process: false`，再把 `decider.base_url` 指向兼容 `/health`、`/v1/systemone` 和 `/v1/systemone/batch` 接口的现有服务。容器中的 `127.0.0.1` 指向应用容器自身，不是另一台 decider 容器。
- **更换模型时**：同时核对 `decider.model` 与 `process_args` 中的 `--model`，避免请求使用的模型名和 sidecar 实际加载的模型不一致。

下载或加载失败时仍按 fail-open 设计进入 `degraded/bypass`，主 HTTP 服务不会被 `required=false` 阻塞，但此时不能认为真实粗筛已经可用。

decider 不需要在“设置 → 模型”中添加为聊天模型。看到 `[mcts]` 启动行或 `shadow_sample` 日志也不能单独证明真实打分成功；应通过 `GET /api/v1/system/decider` 同时检查 `data.effective`、sidecar `state` 是否 `ready`、`bypass` 状态和实际 band/计数。

### 推断结果如何参与检索

- **Wiki 优先（`wiki_first`）**：先在启用了 Wiki 的知识库中做有界页面探测；强命中时走 Wiki 结果，不足时回退普通片段检索。支持按轮次探测策略和并发/race 策略，弱页面可再交给 decider 验证。
- **INFER_EXPAND**：在普通片段召回之后、Rerank 之前，沿已应用的推断边做一跳扩展，把相关 Wiki 页面加入候选上下文；扩展结果仍可被后续重排淘汰。
- **Neo4j 镜像**：可选地把已应用推断边同步到图谱侧，用于图检索或进一步扩展；不是默认部署的必要组件。

这些读取侧能力只消费符合状态的推断结果。MCTS 离线推断、Wiki 优先和 INFER_EXPAND 是三个不同层次，不应把其中任意一个开关误认为已经启用了全部功能。

### 预设模式

当前默认是 `assist`。在 `config/config.yaml` 中可通过 `mcts.preset` 切换整组开关，而不是逐项随意拼接：

| 预设 | 实际作用 |
| --- | --- |
| `off` | 不启用 MCTS 推断层，保持基础知识库、检索和 Wiki 行为。 |
| `shadow` | 启用 MCTS、decider gate 和标定路径；drop 候选也全部交给 LLM 终审，用于比较粗筛分档与终审结果。默认不开启 Wiki 优先、入库自动触发、周期巡检、INFER_EXPAND 或 Neo4j 镜像。 |
| `assist` | **当前默认。** 在推断与粗筛/终审之上启用 Wiki 优先检索；仍不开启自动触发、周期巡检、INFER_EXPAND 和图谱镜像。 |
| `full` | 展开完整组合：推断、Wiki 优先、入库触发、周期巡检、INFER_EXPAND 和 Neo4j 镜像。使用前应确认模型额度、队列容量、decider 和 Neo4j 等配套条件。 |

`shadow` 用于短期标定，不是省资源的运行模式：它不按 drop 分档裁剪，也不套用正常 judge 的单轮配额，可能显著增加模型调用和费用。

### 与 WeKnora 基础版的差异

| 方向 | 基础版主要链路 | 当前 MSTC 版本新增或增强 |
| --- | --- | --- |
| 知识组织 | 文档解析、分块索引、普通检索和 Wiki 页面组织 | 在 Wiki 之上增加跨页面候选关系发现与持久化推断边 |
| 关系搜索 | 主要依赖已有页面、引用、检索分数和常规图关系 | 增加按锚点执行的 MCTS 选择、扩展、模拟、回传及硬预算控制 |
| 判定成本 | 需要模型判断时直接走模型调用 | 增加 decider 粗筛、LLM 终审、直通抽检、审计与失败降级 |
| 异步可靠性 | 使用既有任务队列处理文档和知识任务 | 增加推断 outbox、稳定 TaskID、防重、租约恢复、失败重试和运行记录 |
| 检索读取 | 以片段召回、Rerank 和已有 Wiki 能力为主 | 可选 Wiki 优先、推断边一跳 INFER_EXPAND 和 Neo4j 推断图镜像 |
| 运维控制 | 各基础功能独立配置 | 增加 `off/shadow/assist/full` 预设、启动状态摘要、decider 状态与标定统计 |
| 兼容策略 | 基础链路默认直接运行 | 新增能力默认以 `assist` 开启；切换为 `off` 后仍走基础链路，数据库变更新增推断相关表与字段 |

这些差异的核心是**增加可开关、可审计的知识推断层**，不是替换原有 RAG、模型或 Wiki 系统。是否提升某一业务数据集的回答质量，需要通过实际检索与问答评测验证，不能仅凭启用 MCTS 推断层作出保证。

## 1. 部署前准备

### 环境要求

- 已安装 Docker，并可正常使用 Docker Compose v2。
- Linux 服务器可直接安装 Docker Engine 与 Compose 插件；Windows 或 macOS 可使用 Docker Desktop。
- 首次构建需要访问软件源、容器镜像源和依赖下载站点。
- 确保宿主机端口未被其他程序占用。源码 Compose 部署默认使用 `80`（Web）和 `8080`（后端 API）；当前已运行的单应用完整镜像使用 `18080`，映射到容器内部 `8080`。
- 文档解析、向量化和模型调用会消耗 CPU、内存及外部模型额度，请根据实际文档量预留资源。

检查 Docker 是否可用：

```bash
docker version
docker compose version
```

### 部署包目录

请完整解压部署包，并保持目录结构不变。所有命令均在包含 `docker-compose.yml` 的根目录执行。不要只复制 Compose 文件单独启动，构建过程还需要应用源码、前端目录、`docker/` 和 `config/` 等内容。

## 2. 首次部署

### 2.1 创建环境配置文件

Linux / macOS：

```bash
cp .env.example .env
```

Windows PowerShell：

```powershell
Copy-Item .env.example .env
```

`.env` 包含数据库密码和加密密钥，只应保存在部署环境中，不要发送给其他无关人员，也不要提交到公共仓库。

### 2.2 修改必填配置

打开 `.env`，至少检查并修改以下项目：

| 配置项 | 说明 |
| --- | --- |
| `DB_PASSWORD` | PostgreSQL 密码。首次启动前设置，使用独立强密码，不要沿用示例密码。 |
| `REDIS_PASSWORD` | Redis 密码。使用独立强密码，不要沿用示例密码。 |
| `JWT_SECRET` | 登录令牌签名密钥。必须显式设置为随机长密钥，避免重启后登录状态异常。 |
| `SYSTEM_AES_KEY` | 敏感配置的落盘加密密钥，必须为 **32 个 ASCII 字节**。设置后须长期妥善保存。 |
| `FRONTEND_PORT` | Web 访问端口，默认 `80`；端口冲突时改为其他端口。 |
| `APP_PORT` | 后端 API 的宿主机映射端口，默认 `8080`。 |
| `TZ` | 时区，默认 `Asia/Shanghai`，可按部署地区调整。 |
| `DISABLE_REGISTRATION` | 是否禁止公开注册。首次建号时保持 `false`，账号创建完成后可改为 `true`。 |

可使用 OpenSSL 生成随机密钥：

```bash
# 生成 JWT_SECRET：64 个十六进制字符
openssl rand -hex 32

# 生成 SYSTEM_AES_KEY：32 个十六进制字符，即 32 个 ASCII 字节
openssl rand -hex 16
```

将命令输出分别填入对应配置项，不要把示例密钥用于正式环境。

### 2.3 保持默认服务连接

使用部署包内置的 PostgreSQL、Redis、文档解析服务和本地文件存储时，以下配置应保持默认值：

```dotenv
DB_DRIVER=postgres
DB_HOST=postgres
DB_PORT=5432
STREAM_MANAGER_TYPE=redis
REDIS_ADDR=redis:6379
DOCREADER_ADDR=docreader:50051
STORAGE_TYPE=local
LOCAL_STORAGE_BASE_DIR=/data/files
AUTO_MIGRATE=true
```

`DB_USER` 和 `DB_NAME` 也应保持清晰、固定并在首次初始化前确认。已有数据的实例不要随意修改数据库名称、数据库账号或存储位置。

如需改用外部数据库、Redis、对象存储或其他向量库，应根据实际环境修改相应配置，不要同时保留相互冲突的连接地址。

### 2.4 构建并启动

```bash
docker compose up -d --build
```

该命令会构建应用、Web 前端和文档解析镜像，并启动所需服务。首次构建需要下载基础镜像和依赖；网络不稳定时可能耗时较长或失败，应先修复网络或镜像源，再重新执行。

该命令适用于本部署包的**源码 Compose 部署**，不是当前已运行的 `weknora-full-app` 单应用完整镜像的启动命令。两种形态的访问地址见下一节。

启动后会自动执行数据库初始化与迁移。普通部署不要关闭 `AUTO_MIGRATE`。

### 2.5 检查运行状态

```bash
docker compose ps
docker compose logs --tail=100 app
docker compose logs --tail=100 docreader
```

确认应用服务健康、数据库迁移没有报错。上述命令和以下默认地址适用于**源码 Compose 部署**：

- Web 界面：`http://localhost`（宿主端口由 `FRONTEND_PORT` 决定，默认 `80`）
- 后端健康检查：`http://localhost:8080/health`（宿主端口由 `APP_PORT` 决定，默认 `8080`）

如果修改了 `FRONTEND_PORT`，例如设为 `8081`，则访问 `http://localhost:8081`。

**当前已运行的单应用完整镜像** `weknora-full-app` 使用 `18080:8080` 端口映射，应改为访问：

- Web 界面与 API 入口：`http://localhost:18080`
- 健康检查：`http://localhost:18080/health`

这里的 `8080` 是容器内部应用端口，不是该单应用实例的宿主机访问端口。在远程服务器部署时，将 `localhost` 换成服务器地址，并确保防火墙或安全组已放行实际使用的宿主端口。

### 2.6 创建账号

系统**没有预置默认账号或测试账号**。首次打开页面后，请进入 `/register` 注册账号，再返回登录页登录。

默认密码规则为 8–32 位，并同时包含字母和数字。如部署方启用了更严格的密码策略，以页面提示为准。

正式开放使用前，建议完成初始账号创建后，在 `.env` 中设置：

```dotenv
DISABLE_REGISTRATION=true
```

然后重新加载服务：

```bash
docker compose up -d
```

### 2.7 添加并选择模型

模型设置分为“添加模型”和“选择要使用的模型”两步。仅添加模型，不代表所有业务已经自动切换到该模型。

#### 添加并测试模型

登录后进入“设置 → 模型”，按实际模型服务填写、保存并测试：

1. **对话模型（Chat / KnowledgeQA）**：用于知识问答、Agent、摘要和生成任务，必须配置。
2. **向量模型（Embedding）**：用于新建知识库、文档向量化和语义检索，必须配置。
3. **重排模型（Rerank）**：可选，用于检索结果重排。
4. **视觉模型（VLM）**：可选，用于图片理解和多模态文档解析。
5. **语音识别模型（ASR）**：可选，用于音视频内容转写。

配置时通常需要提供商、模型名称、Base URL 和 API Key。模型名称与接口地址必须与服务提供商的实际信息一致。系统可连接兼容接口或本地模型服务，但部署方需保证应用容器能够访问对应地址。

#### 设置默认模型与按需选择

1. 在空间的“默认配置”中设置默认对话、轻量生成、Embedding、Rerank、VLM 和 ASR 模型，作为该空间的基础配置。
2. 智能体、知识库或单次对话页面提供模型选项时，可以针对当前资源或任务显式选择模型，不必所有场景都使用同一个对话模型。
3. 选择优先级为：**资源或任务显式选择的模型 > 空间默认模型 > 部署内置默认模型**。如果页面没有提供单独选项，通常使用空间默认配置。

#### MSTC 推断使用的模型

- `mcts.judge.model` 只指定 MCTS 候选关系的 LLM 终审模型；留空时，按空间可用的对话模型选择逻辑确定。
- OpenDecider-nano 是独立的粗筛 sidecar：程序随新构建的应用镜像提供，权重首次启动自动下载到 `/data/models/opendecider/hub` 并持久化；它不会在普通对话模型下拉框中作为聊天模型使用，也不替代 Embedding 或 Rerank。

模型未配置或连接失败时，系统界面仍可打开，但文档向量化、知识问答或其他生成任务无法正常完成。

### 2.8 开始使用

1. 创建知识库，并选择已配置的模型。
2. 上传文档，等待解析和索引完成。
3. 在知识库中发起提问，检查回答及引用。
4. 根据需要创建 Wiki、管理空间成员或继续导入资料。

外部模型调用可能产生费用，请在正式导入大量文档前确认模型额度、并发限制和计费规则。

## 3. 配置说明

### `.env` 与 `config/config.yaml`

- `.env`：保存端口、数据库、Redis、存储、密钥和注册策略等部署级配置。
- `config/config.yaml`：应用运行配置，Compose 会将其挂载到应用容器。自定义后应随部署一同备份。

修改 `.env` 后通常无需重新构建镜像，执行以下命令使容器重新读取配置：

```bash
docker compose up -d
```

### MSTC 功能开关

**当前默认开启，预设为 `assist`。** 即使配置中省略 `mcts.preset`，代码也会按 `assist` 展开。该默认值开启 MCTS、decider gate 和 Wiki 优先，但不会自动开启入库触发、周期巡检、INFER_EXPAND 或 Neo4j 镜像。新镜像已内置 decider 程序，权重首次启动自动下载；下载或加载失败时按 `bypass` 降级。

#### OpenDecider-nano 粗筛如何工作

- 输入：每个候选一条 pointwise 状态。`query` 取来源页标题加摘要，`relation` 取候选关系，`candidate` 取目标页标题、摘要以及最多两段、每段 300 字的证据文本；送入打分前 query 截断到 400 字、candidate 截断到 1200 字。状态渲染为 `query: … / relation: … / candidate: …`；当估算 token 数超过 `decider.max_state_tokens`（ASCII 每 4 字符按 1 token、每个非 ASCII 字符按 1 token）时，只截断 candidate 并追加 `…`。
- 请求：按完全相同的 question 分组后发往随镜像内置的 sidecar `/v1/systemone/batch`，`model` 取配置值。问题类型为 `score`，档位为 `reject, weak, support, strong`（`gate.question_type=noul` 时为 `no/yes`）。若响应带非零 `output_tokens`，说明应答方不是预期的打分服务，整批直接判为失败。
- 分数：sidecar 返回每个档位的概率。gate 校验该向量（无负数、NaN、Inf，和为 1 且误差不超过 1e-3），再按期望档位 `Σ i·p_i/(n−1)` 映射到 `[0,1]`，全程没有 sigmoid；只把 argmax 档位保留用于展示。
- 分档：分数区间为左闭右开，`< 0.30` 为 `drop`，`[0.30, 0.55)` 为 `borderline`，`≥ 0.55` 为 `keep`。`bypass` 不是分数档位，而是“未做判断”：gate 关闭、sidecar 未就绪、中文候选被跳过、翻译失败、队列过载或协议错误时都会落到这里。
- 直通：`keep` 且分数 `≥ 0.90`、`gate.direct_pass_enabled` 未关闭（默认开启）、审计熔断器未打开时，该边标记为 `judge_source=gate_direct` 与 `needs_audit=true`，跳过 LLM 终审调用；按 `gate.direct_pass_sample_ratio`（默认 0.10）抽中的部分仍会重判作为审计样本。
- 中文候选：`lang=zh` 或汉字在非空白字符中占比超过 20% 即判定为中文。`zh_mode=translate`（默认）会先把 query 和 candidate 翻译成英文再打分，翻译失败则整对 bypass；`zh_mode=skip` 以 `zh_skip` 直接 bypass；`zh_mode=force` 原样送入中文，用于离线评估。
- 影子模式：真实 `drop` 仍计入 drop 计数，但以 `borderline` 交给下游并带上 `shadow_drop=true`；同时禁用直通、冻结审计熔断器，保证每个候选都拿到 LLM 终审结果用于标定。
- 不可用兜底：gate 关闭、sidecar 未就绪（启动、健康检查、探测失败）、电路打开或审计熔断器打开时，全部候选 bypass 并升级给 LLM 终审。仅某批 HTTP 失败、超时、结果数量不符或单条答案非法时，只降级该批或该条。bypass 与降级都不会丢弃候选；若终审也失败，该边分数记 0 且不写回。

#### MCTS 如何给候选打分

- 分数来源：粗筛只负责剔除明显负例，幸存候选由 LLM 终审给出 `[0,1]` 分数，这个分数才是落库的置信度。直通边复用粗筛分数。粗筛预算耗尽、未配置终审、终审 run 额度用尽，或返回的判定数量不足时，该边变为代理分数 `0.6 × gate 分数`（粗筛被 bypass 时用 `0.6 × 候选先验`），且永不可写；终审调用失败则标记为失败、分数记 0，同样不写回。
- UCT：选择阶段最大化 `Q + 1.2 × sqrt(ln(N_parent) / N_child)`，其中 `Q = winSum / visits`；未访问子节点视为无穷大，叶子分数逐层回传到根。每次扩展最多取 `mcts.branching=6` 个候选、`mcts.max_depth=3` 层；单次运行受 `mcts.budget_seconds=20`、500 个候选和 50 个锚点的上限约束。
- 叶子批量打分：某个节点展开出的候选会作为一批交给叶子打分器。适配器先按每 256 条状态分块跑粗筛，再把全部幸存者交给一次 `JudgeBatch`，内部按 `judge.batch_size=8` 分块、`judge.concurrency=2` 并发；某个粗筛分块失败则该块降级为 bypass，某个终审分块失败则这些边标记为失败。
- 回传奖励：`0.55×judge + 0.20×structural + 0.15×evidence + 0.10×type prior − 0.20×redundancy − 0.10×degree`，并截断到 `[0,1]`。该值只用于引导搜索，不是落库置信度。
- 落库状态按终审分数划分：`≥ 0.85` 为 `applied`，`[0.65, 0.85)` 为 `pending_review`，`[0.45, 0.65)` 为 `weak`，`< 0.45` 为 `rejected`。只有非代理且分数 `> 0` 的边会落库，分数为 0 的边不写入。
- 写回：只有 `applied` 边会写进页面正文，且需 `mcts.write_content_block` 打开（默认打开）。写入前会比较 `content_block_sha`；若标记区内的内容已被人工修改，则跳过该页并把来源边标记为 `content_conflict`，不覆盖既有内容。`pending_review`、`weak`、`rejected` 只留在关系表。Neo4j 镜像开启时同样只镜像 `applied` 边。

开关位于部署根目录的 `config/config.yaml`，Compose 会把该文件挂载到应用容器。请修改文件中已有的同名键，不要追加重复的 `wiki_first`、`mcts` 或 `decider` 顶级块。

需要完整关闭时，将现有配置中的对应键改为：

```yaml
wiki_first:
  enabled: false

mcts:
  preset: "off"
  enabled: false
  gate:
    enabled: false

decider:
  enabled: false
```

不要只把 `mcts.enabled` 改为 `false`：默认预设会重新展开为开启。`preset: "off"` 也不能与任何显式开启的单项开关并存，否则启动校验会报告冲突；如果曾手动开启其他 MCTS 单项，也应一并关闭。恢复默认时，将 `preset` 改回 `"assist"`，并把上面列出的四个 `enabled` 恢复为 `true`。

可选预设为 `off`、`shadow`、`assist` 和 `full`，具体差异见上文“预设模式”。不要在未评估模型额度、队列容量和配套组件时直接启用 `full`；`shadow` 也会因全量终审显著增加模型调用量。

修改后执行 `docker compose restart app`，核对启动日志中的 `[mcts] preset=... gate=...` 摘要，并在通过认证后请求 `GET /api/v1/system/decider` 检查实际状态。MSTC 默认开启不代表可以省略对话模型；没有可用模型时，普通问答和 LLM 终审仍无法完成。

## 4. 日常运维

### 重新加载配置

```bash
docker compose up -d
```

### 重启应用

```bash
docker compose restart app
```

### 停止与恢复

```bash
# 停止服务，保留容器和数据卷
docker compose stop

# 恢复已停止的服务
docker compose start
```

### 查看日志

```bash
docker compose logs -f app
docker compose logs -f docreader
docker compose logs -f postgres
```

按 `Ctrl+C` 退出日志跟随，不会停止容器。

### 移除服务

```bash
docker compose down
```

该命令移除容器和网络，但默认保留命名数据卷。**不要执行 `docker compose down -v`，除非已经备份并明确需要永久删除数据库和上传文件。**

## 5. 数据与备份

默认本地部署需要重点保护以下内容：

| 内容 | 用途 |
| --- | --- |
| `postgres-data` 数据卷 | 用户、空间、知识库元数据、索引及相关业务数据。 |
| `data-files` 数据卷 | 使用本地存储时保存的上传文件与生成资源。 |
| `.env` | 数据库连接、密钥和其他部署参数。 |
| `config/config.yaml` | 应用配置及部署方所做的定制。 |

`docreader-tmp` 主要是文档解析临时文件，通常无需作为业务数据备份。

备份时应同时覆盖数据库、上传文件、配置和密钥。仅备份数据库而不备份 `SYSTEM_AES_KEY`，会导致已加密的模型密钥等敏感配置无法恢复。恢复演练也应在隔离环境中定期进行。

## 6. 升级部署包

1. 备份数据库、上传文件、`.env` 和自定义配置。
2. 在原部署目录中替换新版文件，尽量保持同一个 Compose 项目目录，以继续复用原有数据卷。
3. 保留原有密钥、数据库名称和存储配置；新版若增加配置项，应合并到现有 `.env`，不要直接用新的示例文件覆盖。
4. 构建并启动新版：

```bash
docker compose up -d --build
```

5. 检查容器状态、迁移日志、登录、模型连接和知识库问答。

已有实例不要通过修改 `DB_NAME`、更换 Compose 项目目录或删除数据卷来“升级”，这些操作可能让原数据无法被新实例直接找到。

## 7. 安全建议

- 所有密码和密钥均使用独立随机值，不使用示例值，不在多人之间明文传播 `.env`。
- 对公网开放时，在 Web 前端前配置 HTTPS 反向代理和访问控制，并限制后端管理接口的暴露范围。
- PostgreSQL 与 Redis 默认不发布到宿主机，不要为了排查问题直接将它们暴露到公网。
- 完成初始账号创建后关闭公开注册，并通过空间和成员权限控制访问范围。
- 定期检查模型 API Key、日志和备份文件的访问权限。

## 8. 常见问题

### 启动时提示端口被占用

修改 `.env` 中的 `FRONTEND_PORT` 或 `APP_PORT`，然后执行 `docker compose up -d`。

### 页面可以打开，但无法登录

先确认是否已注册账号；系统没有默认账号。再检查 `app` 日志以及 `JWT_SECRET` 是否已固定配置。

### 文档一直处于处理中

查看 `app` 与 `docreader` 日志，检查向量模型配置、模型服务连通性、文档大小和可用资源。

### 问答失败或提示模型错误

检查对话模型和向量模型的名称、Base URL、API Key、额度及容器到模型服务的网络连接。

### 修改配置后没有生效

在部署根目录执行 `docker compose up -d`，并确认修改的是当前 Compose 实际读取的 `.env`。

### 升级后看不到原有数据

确认是否仍在原 Compose 项目目录启动、是否复用了原数据卷，以及数据库名称和存储配置是否被修改。不要通过删除数据卷反复尝试。

## 赞赏支持

如果这个分发版本对你有帮助，欢迎请作者喝杯咖啡，谢谢支持。

- 微信号：`a7wink_89`

<p align="center">
  <img src="docs/assets/wechat-pay-qr.png" alt="微信收款码" width="240">
</p>

## 许可与归属

本分发版本是 [WeKnora](https://github.com/Tencent/WeKnora)（Copyright (C) 2026 Tencent）的修改版本，采用 MIT 许可证。

- **项目代码**：MIT，见 [LICENSE](LICENSE)。
- **本分发版本的修改**：Copyright (C) 2026 githuBlijingai，见 [NOTICE](NOTICE)。
- **第三方组件**：见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)、[THIRD_PARTY_LICENSES.txt](THIRD_PARTY_LICENSES.txt) 与 `licenses/` 目录。

本分发版本与腾讯无隶属、背书或赞助关系。“WeKnora” 等名称与商标归各自权利人所有。
