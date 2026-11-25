# MSTC Knowledge Base

<p align="center">
  <img src="docs/assets/flower-cat.png" alt="flower-cat logo" width="104">
</p>

<p align="center"><sub>Codename <strong>flower-cat</strong></sub></p>

**English** · [简体中文](./README_CN.md)

**MSTC is a modified version based on Tencent's open-source [WeKnora](https://github.com/Tencent/WeKnora), with respect and thanks to the original project and its contributors.** It is designed for private deployment and provides document parsing, knowledge-base management, semantic search, cited question answering, wiki organization, and multi-user workspace management. Model services are configured by the operator, and business data remains in the operator's environment.

This guide is for recipients of a complete deployment package. It covers configuration, startup, verification, daily use, and upgrades. No external source repository needs to be cloned.

Source repository: [Team-MakerClan/weknora-mcts](https://github.com/Team-MakerClan/weknora-mcts).

## Architecture and the MSTC Core

**MSTC is the name of this distribution; its main enhancement is a knowledge-inference layer based on MCTS (Monte Carlo Tree Search).** It does not change the basic responsibilities of chat or embedding models. Instead, it adds a switchable flow on top of documents, wikis, and retrieval: candidate discovery → search → coarse filtering → final judgement → persisted inferred links → retrieval enhancement. The current default is the `assist` preset, which enables this flow.

### Technical Layers

| Layer | Responsibilities | Current implementation |
| --- | --- | --- |
| Interaction | Login, workspaces and permissions, model settings, knowledge bases, conversations, wikis, and administration | Vue 3, TypeScript, and Vite; Nginx serves the UI and proxy in Compose, while the all-in-one application image serves the UI through the Go service |
| API and access | REST APIs, authentication, routing, MCP/Agent access | Go and Gin; routes and handlers are under `internal/router` and `internal/handler` |
| Application services | Documents, knowledge bases, retrieval and QA, model management, wikis, tasks, and inference orchestration | `internal/application/service`; conversations use a plugin-based chat pipeline |
| MCTS inference | Candidate generation, UCT search, budgets, decider filtering, LLM judgement, and inferred-link writes | `internal/application/service/mcts`, `inference*.go`, and `internal/infrastructure/decider` |
| Tasks and integration | Asynchronous work, deduplication, retries, periodic sweeps, document parsing, and external model calls | Redis/Asynq, an inference outbox, DocReader gRPC, and model-provider adapters |
| Data and infrastructure | Business data, vector/search indexes, files, graph mirroring, and dependency wiring | PostgreSQL, local or object storage, and optional Neo4j; repositories are under `internal/application/repository`, with wiring in `internal/container` |

### Base Retrieval and Wiki Flow

1. DocReader parses documents and extracts text, images, and other supported content.
2. Content is chunked, embedded, and indexed into searchable knowledge fragments.
3. A query runs vector/full-text and other configured recall, optionally followed by reranking, before the chat model generates a cited answer.
4. The wiki flow organizes material into pages and retains links between pages and their source content.

This base flow works independently. The MCTS inference layer is not required to start the system or perform ordinary question answering.

### What MCTS Does Here

Cross-document material often contains implicit relationships: two pages may discuss the same entity, a page may lack a cross-reference, or several fragments may support a common topic. Asking an LLM to judge every possible pair is expensive, while fixed-width search cannot concentrate the budget on the most promising branches.

MCTS is used to **search for wiki-page relationship combinations that deserve final judgement within explicit depth, branching, and model-call budgets**. It is not a chat model, does not directly generate the final answer, and does not replace vector retrieval.

- **State**: a hypothesized set of relationship edges starting from an anchor page.
- **Action**: attach one candidate edge or stop expanding.
- **Selection**: UCT balances high-value branches against underexplored branches.
- **Expansion and simulation**: expand a candidate and estimate branch value through deterministic greedy traversal and leaf-candidate scoring.
- **Backpropagation**: propagate the simulated value along the search path to update visits and values.
- **Output**: candidate/inferred relationships with sources, evidence, scores, audit state, and run records—not an unsupported natural-language conclusion.

Candidate sources include missing cross-references, orphan pages, graph neighbors, chunk co-occurrence, same-document relationships, semantic title similarity, and taxonomy. The search body depends on read-only fact interfaces rather than directly on PostgreSQL or Neo4j, keeping infrastructure outside the search core.

### End-to-End Inference Flow

```text
Wiki pages and source references
        ↓
Manual run / ingest trigger / periodic sweep (switch-dependent)
        ↓
Inference outbox → Redis/Asynq mcts:infer task
        ↓
Anchor selection and multi-source candidate generation
        ↓
MCTS: selection → expansion → simulation → backpropagation
        ↓
OpenDecider-nano coarse gate (drop / borderline / keep / bypass)
        ↓
Structured final judgement by the LLM judge using evidence
        ↓
Persist eligible inferred links and run records
        ↓
Wiki-first retrieval / INFER_EXPAND / optional Neo4j graph mirror
```

The task layer uses a stable per-knowledge-base TaskID to prevent duplicate submission. Outbox leases, retries, and terminal states support recovery after failures. Inference runs, candidates, and applied relationships are recorded separately for auditing and troubleshooting.

### Coarse Filtering, Final Judgement, and Degradation

- **Decider gate**: an independent OpenDecider-nano sidecar scores candidate states in batches and assigns bands to reduce expensive LLM calls. It is not a normal chat, embedding, or rerank model.
- **LLM judge**: reads each candidate relationship and its evidence, then returns a structured score and reason. Set `mcts.judge.model` explicitly, or leave it empty to use the workspace's available-chat-model selection logic.
- **Budgets and safety bounds**: defaults include depth 3, branching 6 per endpoint, 500 candidates, and a 20-second wall-clock budget per run. Additional limits cover gate/judge calls, inferred edges per page, and inferred-edge ratio.
- **Fail-open degradation**: sidecar, health-check, or scoring failures move candidates to `bypass` so the LLM path can continue instead of making the main service unavailable. `decider.required=true` turns the startup dependency into a hard requirement.

**Newly built application images bundle the `opendecider` executable and HTTP serving dependencies; model weights are not baked into the image and are downloaded automatically on first startup.** With the default `assist` preset, the main process runs `opendecider serve --model manjunathshiva/opendecider-nano` and marks the sidecar `ready` only after weight loading, health checks, and a real inference probe succeed. Older images do not contain the program; rebuild from the updated source, for example with `docker compose up -d --build app`.

No manual decider installation is needed by default. The mirrors and storage locations are:

- **China-friendly mirrors**: Python build dependencies use Tsinghua's PyPI mirror, `https://pypi.tuna.tsinghua.edu.cn/simple`, while runtime weights use `https://hf-mirror.com`. Adjust `PIP_INDEX_ARG`, `OPENDECIDER_VERSION_ARG`, and `HF_ENDPOINT` in `.env` if needed.
- **Weight directory**: the container's cache root is `/data/models/opendecider`, and the actual Hugging Face cache is **`/data/models/opendecider/hub`**. Nano files normally appear below `models--manjunathshiva--opendecider-nano/` in that cache. The corresponding `.env` keys are `HF_HOME` and `HF_HUB_CACHE`; their defaults normally need no changes.
- **Persistence and first-start delay**: Compose mounts this directory as the named volume `decider-models`. The first download is about 0.8 GB, so `decider.boot_timeout` defaults to `30m`; later starts reuse the cache. Recreating the container preserves the volume, but `docker compose down -v` or manually deleting the volume removes the weights.
- **Existing service (optional)**: to bypass the bundled process, set `decider.manage_process: false` and point `decider.base_url` to a service compatible with `/health`, `/v1/systemone`, and `/v1/systemone/batch`. Inside a container, `127.0.0.1` refers to the application container itself, not another decider container.
- **When changing models**: check both `decider.model` and `--model` in `process_args` so the requested model name matches the model loaded by the sidecar.

Download or loading failures still enter `degraded/bypass` under the fail-open design. With `required=false`, they do not block the main HTTP service, but real coarse filtering is not available in that state.

Do not add the decider as a chat model under **Settings → Models**. An `[mcts]` startup line or `shadow_sample` log alone does not prove real scoring. Use `GET /api/v1/system/decider` to inspect `data.effective`, verify that the sidecar `state` is `ready`, and check `bypass` plus actual band/counter data.

### How Inferred Results Enter Retrieval

- **Wiki-first (`wiki_first`)**: performs a bounded page probe in wiki-enabled knowledge bases. Strong hits use the wiki lane; insufficient results fall back to ordinary chunk retrieval. Probe policies and race scheduling are supported, and weak pages can optionally be verified by the decider.
- **INFER_EXPAND**: after ordinary chunk recall and before reranking, follows applied inferred links by one hop and adds related wiki pages to the candidate context. The reranker can still discard expanded results.
- **Neo4j mirror**: optionally synchronizes applied inferred links to the graph side for graph retrieval or further expansion. It is not required by the default deployment.

These read-side capabilities consume inferred results in the appropriate state. Offline MCTS inference, wiki-first retrieval, and INFER_EXPAND are separate layers; enabling one switch does not imply that all of them are active.

### Presets

The current default is `assist`. Use `mcts.preset` in `config/config.yaml` to switch the coherent bundle instead of combining individual switches arbitrarily:

| Preset | Effective behavior |
| --- | --- |
| `off` | Leaves the MCTS inference layer disabled and retains base knowledge-base, retrieval, and wiki behavior. |
| `shadow` | Enables MCTS, the decider gate, and calibration. Drop-band candidates also go to the LLM judge so gate bands can be compared with final verdicts. It does not enable wiki-first, ingest triggers, periodic sweeps, INFER_EXPAND, or Neo4j mirroring by default. |
| `assist` | **Current default.** Adds wiki-first retrieval to inference and coarse/final judgement. Automatic triggers, periodic sweeps, INFER_EXPAND, and graph mirroring remain off. |
| `full` | Expands the complete bundle: inference, wiki-first, ingest triggers, periodic sweeps, INFER_EXPAND, and Neo4j mirroring. Confirm model quotas, queue capacity, decider readiness, and Neo4j support before use. |

`shadow` is a short-term calibration mode, not a resource-saving mode. It does not prune the drop band and does not apply the normal per-run judge quota, so it can significantly increase model calls and cost.

### Differences from the Base WeKnora Version

| Area | Base flow | Additions or enhancements in this MSTC version |
| --- | --- | --- |
| Knowledge organization | Document parsing, chunk indexing, ordinary retrieval, and wiki-page organization | Cross-page candidate discovery and persisted inferred links above the wiki layer |
| Relationship search | Existing pages, citations, retrieval scores, and ordinary graph relationships | Anchor-based MCTS selection, expansion, simulation, backpropagation, and hard budgets |
| Judgement cost | Direct model calls when model judgement is required | Decider coarse filtering, LLM final judgement, direct-pass sampling, auditing, and failure degradation |
| Asynchronous reliability | Existing task queues for document and knowledge work | Inference outbox, stable TaskIDs, deduplication, lease recovery, retries, and run records |
| Retrieval reads | Chunk recall, reranking, and existing wiki capabilities | Optional wiki-first retrieval, one-hop inferred-link INFER_EXPAND, and a Neo4j inferred-graph mirror |
| Operational control | Independent settings for base features | `off/shadow/assist/full` presets, startup status summaries, decider state, and calibration statistics |
| Compatibility | The base flow runs directly | New capabilities default to `assist`; `off` returns to the base flow, while schema changes add inference-related tables and fields |

The central difference is **an optional, auditable knowledge-inference layer**, not a replacement for the existing RAG, model, or wiki systems. Any quality improvement on a business dataset must be established through retrieval and question-answering evaluation; enabling MCTS alone does not guarantee better answers.

## 1. Before You Start

### Requirements

- Docker with a working Docker Compose v2 installation.
- Docker Engine with the Compose plugin on Linux servers, or Docker Desktop on Windows and macOS.
- Network access to package repositories, container registries, and dependency download sites for the first build.
- Available host ports. A source Compose deployment defaults to `80` for the web interface and `8080` for the backend API. The currently running all-in-one application image uses host port `18080`, mapped to container port `8080`.
- Sufficient CPU, memory, and external model capacity for document parsing, embedding, and generation workloads.

Check the Docker installation:

```bash
docker version
docker compose version
```

### Package Layout

Extract the complete package and preserve its directory structure. Run every command from the root directory containing `docker-compose.yml`. Do not copy the Compose file elsewhere and start it alone: the build also requires the application source, frontend directory, `docker/`, `config/`, and related files.

## 2. First Deployment

### 2.1 Create the Environment File

Linux / macOS:

```bash
cp .env.example .env
```

Windows PowerShell:

```powershell
Copy-Item .env.example .env
```

The `.env` file contains database passwords and encryption keys. Keep it inside the deployment environment, do not distribute it to unrelated parties, and do not commit it to a public repository.

### 2.2 Set the Required Values

Open `.env` and review at least the following settings:

| Setting | Purpose |
| --- | --- |
| `DB_PASSWORD` | PostgreSQL password. Set a unique, strong password before the first startup; do not keep the example password. |
| `REDIS_PASSWORD` | Redis password. Use a separate, strong password instead of the example value. |
| `JWT_SECRET` | Signing key for login tokens. Set an explicit random key so restarts do not disrupt login state unexpectedly. |
| `SYSTEM_AES_KEY` | Encryption key for sensitive stored configuration. It must be exactly **32 ASCII bytes** and must be retained permanently. |
| `FRONTEND_PORT` | Web port, default `80`. Change it if the port is already occupied. |
| `APP_PORT` | Host port mapped to the backend API, default `8080`. |
| `TZ` | Time zone, default `Asia/Shanghai`. Adjust it for the deployment location. |
| `DISABLE_REGISTRATION` | Controls public registration. Keep it `false` while creating the initial account, then set it to `true` if self-registration is not required. |

Random keys can be generated with OpenSSL:

```bash
# JWT_SECRET: 64 hexadecimal characters
openssl rand -hex 32

# SYSTEM_AES_KEY: 32 hexadecimal characters, representing 32 ASCII bytes
openssl rand -hex 16
```

Copy the outputs into the corresponding settings. Never use example keys in a production deployment.

### 2.3 Keep the Default Internal Service Addresses

When using the PostgreSQL, Redis, document parser, and local file storage included in the package, retain these defaults:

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

Review `DB_USER` and `DB_NAME` before the database is initialized and keep them stable afterward. Do not casually change the database name, database account, or storage location on an instance that already contains data.

If external databases, Redis, object storage, or vector stores are required, update the relevant settings for the actual environment and remove conflicting internal connection addresses.

### 2.4 Build and Start

```bash
docker compose up -d --build
```

This builds the application, web frontend, and document parser images, then starts the required services. The first build downloads base images and dependencies. Slow or unstable networking can make it take longer or fail; fix the network or registry configuration before retrying.

This command is for the package's **source Compose deployment**, not for starting the currently running `weknora-full-app` all-in-one application container. The access addresses for the two forms are distinguished in the next section.

Database initialization and migrations run automatically at startup. Keep `AUTO_MIGRATE` enabled for a standard deployment.

### 2.5 Verify the Services

```bash
docker compose ps
docker compose logs --tail=100 app
docker compose logs --tail=100 docreader
```

Confirm that the application is healthy and database migrations have completed without errors. The commands above and the following default addresses apply to a **source Compose deployment**:

- Web interface: `http://localhost` (the host port is set by `FRONTEND_PORT`, default `80`)
- Backend health check: `http://localhost:8080/health` (the host port is set by `APP_PORT`, default `8080`)

If `FRONTEND_PORT` was changed to `8081`, for example, open `http://localhost:8081`.

The **currently running all-in-one application container**, `weknora-full-app`, uses the port mapping `18080:8080`, so its addresses are:

- Web interface and API entry point: `http://localhost:18080`
- Health check: `http://localhost:18080/health`

Here, `8080` is the application port inside the container, not the host access port for this all-in-one instance. On a remote server, replace `localhost` with the server address and allow the actual host port through the firewall or security group.

### 2.6 Create an Account

There is **no preinstalled default or test account**. Open `/register`, create an account, and then sign in through the login page.

The default password rule is 8–32 characters containing both letters and numbers. If stricter password rules are enabled, follow the requirements shown in the interface.

For production use, disable public registration after creating the initial accounts:

```dotenv
DISABLE_REGISTRATION=true
```

Apply the change:

```bash
docker compose up -d
```

### 2.7 Add and Select Models

Model setup has two steps: adding models and selecting the models to use. Adding a model does not automatically switch every workload to it.

#### Add and Test Models

After signing in, open **Settings → Models**, then enter, save, and test the available model services:

1. **Chat model (Chat / KnowledgeQA)**: required for knowledge-base answers, agents, summaries, and generation tasks.
2. **Embedding model**: required for knowledge-base creation, document vectorization, and semantic retrieval.
3. **Rerank model**: optional; reranks retrieval results.
4. **Vision-language model (VLM)**: optional; used for image understanding and multimodal document parsing.
5. **Speech recognition model (ASR)**: optional; transcribes audio and video content.

A typical configuration includes the provider, model name, Base URL, and API Key. Model names and endpoints must match the actual provider. Compatible hosted APIs and local model services can be used, but the application container must be able to reach their addresses.

#### Set Defaults and Select Models per Task

1. In the workspace's **Default Configuration**, select the default chat, lightweight-generation, embedding, rerank, VLM, and ASR models for that workspace.
2. When an agent, knowledge base, or individual conversation provides a model selector, explicitly choose a model for that resource or task; not every scenario must use the same chat model.
3. The precedence is **an explicitly selected resource/task model > the workspace default > the deployment's built-in default**. If no separate selector is available, the workspace default is normally used.

#### Models Used by MSTC Inference

- `mcts.judge.model` specifies only the LLM that performs final judgement of MCTS candidate relationships. If empty, the workspace's available-chat-model selection logic is used.
- OpenDecider-nano is an independent coarse-filtering sidecar. Newly built application images include the program; weights download automatically on first startup into `/data/models/opendecider/hub` and persist across container recreation. It does not appear as a chat model in ordinary model selectors and does not replace embedding or rerank models.

The web interface can still open when models are missing or unreachable, but document embedding, question answering, and other generation tasks will not complete correctly.

### 2.8 Start Using the System

1. Create a knowledge base and select the configured models.
2. Upload documents and wait for parsing and indexing to finish.
3. Ask questions in the knowledge base and verify the answers and citations.
4. Create wikis, manage workspace members, or import additional material as needed.

External model calls may incur charges. Before importing a large document set, confirm model quotas, concurrency limits, and pricing.

## 3. Configuration

### `.env` and `config/config.yaml`

- `.env` stores deployment settings such as ports, database, Redis, storage, keys, and registration policy.
- `config/config.yaml` contains application runtime configuration and is mounted into the application container. Back it up with the deployment if it has been customized.

After changing `.env`, rebuilding images is normally unnecessary. Recreate the affected containers so they read the updated values:

```bash
docker compose up -d
```

### MSTC Feature Switches

**MSTC is enabled by default with the `assist` preset.** If `mcts.preset` is omitted, the code also expands it as `assist`. This default enables MCTS, the decider gate, and wiki-first retrieval, but not ingest triggers, periodic sweeps, INFER_EXPAND, or Neo4j mirroring. New images bundle the decider program and download its weights on first startup; download or loading failures degrade the gate to `bypass`.

#### How the OpenDecider-nano coarse gate works

- Input: one pointwise state per candidate. `query` is the source page title plus summary, `relation` is the candidate relation, and `candidate` is the target page title plus summary plus up to two evidence excerpts of 300 runes each; the query is capped at 400 runes and the candidate at 1200 before scoring. The state is rendered as `query: … / relation: … / candidate: …`; when the estimated token count exceeds `decider.max_state_tokens` (four ASCII runes per token, one token per non-ASCII rune), only the candidate is truncated with `…`.
- Request: states are grouped by identical question and posted to the bundled sidecar's `/v1/systemone/batch` with `model` from config. The question type is `score` with criteria `reject, weak, support, strong` (or `no/yes` when `gate.question_type=noul`). A batch whose `output_tokens` is non-zero is rejected, because that means the wrong service answered.
- Score: the sidecar returns one probability per level. The gate validates the vector (no negative/NaN/Inf, sum 1 ±1e-3) and computes the expected level `Σ i·p_i/(n−1)` over `[0,1]`; there is no sigmoid. The argmax level is kept for display only.
- Bands are half-open on that score: `< 0.30` is `drop`, `[0.30, 0.55)` is `borderline`, `≥ 0.55` is `keep`. `bypass` is not a score band: it means the gate abstained (disabled, sidecar not ready, Chinese skipped, translation failed, queue overload, protocol error).
- Direct pass (Q9): a `keep` edge with score `≥ 0.90`, `gate.direct_pass_enabled` not disabled (enabled by default) and the audit breaker not open is marked `judge_source=gate_direct` with `needs_audit=true`, and the LLM judge call is skipped; a `gate.direct_pass_sample_ratio` fraction (default 0.10) is still re-judged as an audit sample.
- Chinese handling: a candidate counts as Chinese when `lang=zh` or when Han runes exceed 20% of non-space runes. `zh_mode=translate` (default) translates query and candidate to English before scoring; a failed translation bypasses the pair. `zh_mode=skip` bypasses with reason `zh_skip`; `zh_mode=force` sends Chinese as-is for offline evaluation.
- Shadow mode: a real `drop` still increments the drop counter but is handed on as `borderline` with `shadow_drop=true`; direct pass is disabled and the audit breaker is frozen, so every candidate receives an LLM verdict for calibration.
- Unavailability fallback: if the gate is disabled, the sidecar is not ready (boot, health, probe), the circuit is open or the audit breaker is open, all candidates are bypassed and escalated to the LLM judge. A batch-level HTTP error, timeout, wrong result count or a single invalid answer degrades only that batch or item. Bypass and degraded never drop a candidate; if the judge also fails, the edge scores 0 and is not written.

#### How MCTS scores a candidate

- Score source: the gate only removes obvious negatives. Every surviving candidate gets an LLM judge score in `[0,1]`, which is the stored confidence. Direct-pass edges reuse the gate score instead. When the gate budget is exhausted, no judge is configured, the judge run quota is used up, or fewer verdicts come back, the edge becomes a proxy at `0.6 × gate score` (`0.6 × candidate prior` when the gate was bypassed) and is never writable. A failed judge call marks the edge failed with score 0, also not written.
- UCT: selection maximizes `Q + 1.2 × sqrt(ln(N_parent) / N_child)`, where `Q = winSum / visits`; unvisited children are treated as infinite, and the leaf reward is back-propagated to the root. Each expansion takes at most `mcts.branching=6` candidates and `mcts.max_depth=3`; a run is bounded by `mcts.budget_seconds=20`, 500 candidates and 50 anchors.
- Leaf batch: all candidates expanded at a node are handed to the leaf scorer as one batch. The adapter runs the gate over them in chunks of 256 states, then passes all survivors to one `JudgeBatch` call, which internally splits them into `judge.batch_size=8` chunks with `judge.concurrency=2`. A failed gate chunk degrades to bypass; a failed judge chunk marks those edges failed.
- Backpropagation reward: `0.55×judge + 0.20×structural + 0.15×evidence + 0.10×type prior − 0.20×redundancy − 0.10×degree`, clamped to `[0,1]`. This only shapes search; it is not the stored confidence.
- Persisted status by judge score: `≥ 0.85` is `applied`, `[0.65, 0.85)` is `pending_review`, `[0.45, 0.65)` is `weak`, `< 0.45` is `rejected`. Only non-proxy edges with score `> 0` are stored; a score of 0 is not stored.
- Write-back: only `applied` edges are rendered into page bodies, and only when `mcts.write_content_block` is on (default on). Before writing, the section hash `content_block_sha` is compared; if the section was edited inside the markers, the page is skipped and the source edges are flagged `content_conflict` instead of being overwritten. `pending_review`, `weak` and `rejected` stay in the link table only. The Neo4j mirror, when enabled, also mirrors applied edges only.


The switches are in `config/config.yaml` under the deployment root, which Compose mounts into the application container. Edit the existing keys rather than appending duplicate top-level `wiki_first`, `mcts`, or `decider` blocks.

To disable the complete layer, change the corresponding existing keys to:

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

Changing only `mcts.enabled` to `false` is insufficient because the default preset expands it back to enabled. `preset: "off"` also conflicts with any explicitly enabled individual switch and causes startup validation to fail; disable any other MCTS switches you previously enabled. To restore the default, set `preset` back to `"assist"` and restore the four `enabled` values above to `true`.

The supported presets are `off`, `shadow`, `assist`, and `full`; see **Presets** above. Do not enable `full` without assessing model quotas, queue capacity, and supporting components. `shadow` also sends every candidate to final judgement and can significantly increase model calls.

Run `docker compose restart app` after editing, check the `[mcts] preset=... gate=...` startup summary, and use the authenticated `GET /api/v1/system/decider` endpoint to inspect actual state. Default-on MSTC does not remove the need for a chat model: ordinary question answering and LLM final judgement still cannot complete without a usable model.

## 4. Routine Operations

### Apply Configuration Changes

```bash
docker compose up -d
```

### Restart the Application

```bash
docker compose restart app
```

### Stop and Resume

```bash
# Stop services while preserving containers and data volumes
docker compose stop

# Resume stopped services
docker compose start
```

### View Logs

```bash
docker compose logs -f app
docker compose logs -f docreader
docker compose logs -f postgres
```

Press `Ctrl+C` to stop following logs; this does not stop the containers.

### Remove Services

```bash
docker compose down
```

This removes containers and networks but preserves named volumes by default. **Do not run `docker compose down -v` unless you have a backup and intentionally want to permanently delete the database and uploaded files.**

## 5. Data and Backups

Protect the following content in a default local deployment:

| Content | Purpose |
| --- | --- |
| `postgres-data` volume | Users, workspaces, knowledge-base metadata, indexes, and related business data. |
| `data-files` volume | Uploaded files and generated resources when local storage is used. |
| `.env` | Database connection settings, keys, and other deployment values. |
| `config/config.yaml` | Application configuration and operator customizations. |

`docreader-tmp` primarily contains temporary document-parsing files and normally does not need to be backed up as business data.

A complete backup covers the database, uploaded files, configuration, and keys. Backing up only the database without `SYSTEM_AES_KEY` can leave encrypted model credentials and other sensitive settings unrecoverable. Test restoration periodically in an isolated environment.

## 6. Upgrade a Deployment

1. Back up the database, uploaded files, `.env`, and customized configuration.
2. Replace the package files in the existing deployment directory. Keep the same Compose project directory where possible so the original volumes are reused.
3. Retain the existing keys, database name, and storage settings. Merge newly introduced settings into the current `.env`; do not overwrite it with a new example file.
4. Build and start the new version:

```bash
docker compose up -d --build
```

5. Check container status, migration logs, login, model connectivity, and knowledge-base question answering.

Do not attempt an upgrade by changing `DB_NAME`, switching to a different Compose project directory, or deleting volumes. These actions can prevent the new instance from locating the existing data.

## 7. Security Recommendations

- Use independent random values for every password and key. Do not use example values or distribute `.env` in plaintext.
- For internet-facing deployments, place the web interface behind an HTTPS reverse proxy and access controls, and limit exposure of backend management endpoints.
- PostgreSQL and Redis are not published to the host by default. Do not expose them to the internet for troubleshooting.
- Disable public registration after initial account creation and use workspace membership and permissions to control access.
- Review access permissions for model API keys, logs, and backup files regularly.

## 8. Troubleshooting

### A Port Is Already in Use

Change `FRONTEND_PORT` or `APP_PORT` in `.env`, then run `docker compose up -d`.

### The Interface Opens but Login Is Not Possible

Confirm that an account has been registered; there is no default account. Then inspect the `app` logs and verify that `JWT_SECRET` has a stable, explicit value.

### Documents Remain in Processing

Inspect the `app` and `docreader` logs. Check embedding-model settings, model-service connectivity, document size, and available resources.

### Question Answering Fails or Reports a Model Error

Check the chat and embedding model names, Base URLs, API Keys, quotas, and network connectivity from the containers to the model services.

### Configuration Changes Have No Effect

Run `docker compose up -d` from the deployment root and confirm that you edited the `.env` file used by the active Compose project.

### Existing Data Is Missing After an Upgrade

Confirm that the services are still running in the original Compose project directory, that the original volumes are being reused, and that database and storage settings were not changed. Do not repeatedly delete volumes while troubleshooting.

## Support the Project

If this distribution saves you time, you can support its maintenance. Thank you.

- WeChat ID: `a7wink_89`

<p align="center">
  <img src="docs/assets/wechat-pay-qr.png" alt="WeChat Pay QR code" width="240">
</p>

## License and Attribution

This distribution is a modified version of [WeKnora](https://github.com/Tencent/WeKnora), Copyright (C) 2026 Tencent, and is licensed under the MIT License.

- **Project code**: MIT, see [LICENSE](LICENSE).
- **Modifications in this distribution**: Copyright (C) 2026 githuBlijingai, see [NOTICE](NOTICE).
- **Third-party components**: see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md), [THIRD_PARTY_LICENSES.txt](THIRD_PARTY_LICENSES.txt) and the `licenses/` directory.

This distribution is not affiliated with, endorsed by, or sponsored by Tencent. "WeKnora" and related marks belong to their respective owners.
