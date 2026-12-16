# `agent-manim` 完整开发计划（Go 后端工程 × Agent 能力双轨对齐版）

> **核心定位**：95%+ 纯 Go 高并发控制面 + Docker 无网限资源沙箱 + Jev/LLM/VLM 快慢思考协同 + 三层自进化科普视频生成平台  
> **技术栈**：Go · Gin (SSE) · Redis (Stream / PubSub / Lua) · PostgreSQL (`pgvector` + `tsvector`) · Docker · FFmpeg · MinIO · LLM / VLM / Embedding / Jev  
> **配套架构与详细设计**：[macro_architecture.html](file:///e:/project/agent-manim/macro_architecture.html) · [docs/AGENT_PIPELINE_DESIGN.md](file:///e:/project/agent-manim/docs/AGENT_PIPELINE_DESIGN.md)

---

## 一、开发总原则与推荐 Go 依赖

### 1. 四条工程铁律
1. **双轨同步，随建随接**：每一阶段 Go 后端模块与对应 Agent/模型/规则能力同步落地（不把 Jev、风控、路由、检索拖到后期返工）。
2. **全链路 Feature Flag 可开关、可降级**：Jev / VLM / 混合检索 / 自进化全部支持配置开关，既支撑 5 组消融评测，也在上游抖动时自动降级保底。
3. **每步必测竞态与泄漏**：并发、限流、状态机、沙箱模块写完必跑 `go test -race ./...`，所有外部调用必带 `context.Context` 与超时。
4. **全程维护 `DEVLOG.md`**：记录真实排错、压测与调优过程，沉淀面试素材。

### 2. 核心 Go 依赖（极简可控，不引重型黑盒框架）
* 网关与并发：`gin`、`golang.org/x/sync/errgroup`、标准库 `context` / `sync/atomic` / `log/slog`
* 数据与存储：`pgx/v5/pgxpool`、`pgvector-go`、`go-redis/v9`、`minio-go/v7`
* 模型通信：Go 原生 `net/http`（完全掌控超时、重试、取消与 Token 埋点）

---

## 二、统一项目目录结构

```text
agent-manim/
├── cmd/
│   ├── server/main.go            # Go HTTP/SSE 网关 + Worker 调度 + 优雅退出
│   └── eval/main.go              # 25 题五组消融自动化评测工具
├── internal/
│   ├── config/                   # 配置与 Feature Flag 加载
│   ├── api/                      # Gin 路由、SSE 推流（快照+心跳+防泄漏）、取消接口
│   ├── queue/                    # Redis Stream 消费者组（XACK / XPENDING / XCLAIM）
│   ├── governance/               # Redis Lua 滑动窗口限流、atomic Token 硬熔断、Trace 埋点
│   ├── orchestrator/             # DAG 有界并发、-ql/-qh 两阶段状态机、断点续传、context 强杀
│   ├── agent/
│   │   ├── client.go             # OpenAI 兼容客户端（强 LLM + 轻量小模型 + 超时重试）
│   │   ├── decision/jev.go       # Jev (System 1) Decisions API 客户端与降级兜底
│   │   ├── context.go            # 动态上下文组装器与 Token 预算截断
│   │   ├── planner.go            # 分镜拆解（顺带产出 retrieval_queries）
│   │   ├── coder.go              # 代码生成 + 危险语句静态预检
│   │   ├── repair.go             # 无状态局部修复（吃清洗 Traceback / VLM JSON）
│   │   ├── vlm.go                # VLM 关键帧视觉质检（结合 Jev Box 定位）
│   │   └── reflector.go          # 异步复盘提炼 Anti-pattern & Verified Skill
│   ├── sandbox/                  # Docker 无网限资源沙箱、docker rm -f 强杀、孤儿 GC、Traceback 裁剪
│   ├── media/                    # FFmpeg 关键帧抽样（3~5 帧）与高清无损拼接
│   ├── memory/                   # Embedding、PG 混合检索(pgvector+tsvector RRF)、归因打分淘汰
│   └── repo/                     # PostgreSQL 乐观锁状态机仓储 & MinIO 预签名直链
├── migrations/
│   ├── 001_init.sql              # 4 张核心表 + pgvector HNSW + tsvector GIN 索引
│   └── seed_memories.sql         # 冷启动 ManimCE 避坑规范与基础 Skill 语料
├── docker/
│   └── manim-sandbox/Dockerfile  # 预装 ManimCE + 中文字体 + 非 root 隔离镜像
├── bench/topics.json             # 25 题分层科普评测集
├── web/index.html                # 极简 SSE 进度与视频播放前端页
├── docker-compose.yml            # PostgreSQL(pgvector) + Redis 7 + MinIO
├── DEVLOG.md                     # 工程踩坑与调优日志
└── go.mod
```

---

## 三、Go 后端 × Agent 双轨对齐执行计划（4 周 · 14 个冲刺 S1 ~ S14）

### Week 1（Day 1 ~ 6）：基础设施、安全沙箱、双引擎模型底座与单 Scene 闭环

| 冲刺 | Go 后端工程轨道 | Agent / 模型与规则轨道（同步接入） | 联合验收标准 |
| :--- | :--- | :--- | :--- |
| **S1**<br>Day 1 | 初始化 `go.mod`、`internal/config`；编写 `docker-compose.yml`（PG16+pgvector / Redis 7 / MinIO）；编写 `migrations/001_init.sql`（4 张核心表 + HNSW/GIN 索引 + 状态乐观锁字段） | 编写 `migrations/seed_memories.sql`（15~20 条冷启动 ManimCE 防重叠/中文字体/废弃 API 避坑规则）；设计统一 Feature Flag 配置结构体 | `docker compose up -d` 全绿；建表与索引初始化一次成功 |
| **S2**<br>Day 2 | 构建 `docker/manim-sandbox/Dockerfile` 镜像；实现 `internal/sandbox/runner.go`（独立临时目录、`--network=none`/CPU/内存/PIDs/超时/`label`、`<-ctx.Done()` 立刻 `docker rm -f` 强杀） | 同步实现 `internal/sandbox/parser.go`（剔除 ANSI/进度条、折叠 Manim 底层栈帧将 Traceback 压缩至 300 字内并提取异常签名）+ 危险 Python 语句静态预检规则 | 跑 `while True: pass` 3 秒超时强杀后 `docker ps -a` 零残留；日志裁剪单测通过 |
| **S3**<br>Day 3~4 | 实现 `internal/agent/client.go`（OpenAI 兼容 HTTP 客户端，同时管理强 LLM + 轻量 mini/flash 小模型；封装 `ctx` 超时、`429/5xx` 指数退避重试、Token/耗时统计回调） | **同步实现 `internal/agent/decision/jev.go`**（Jev HTTP Decisions API：`Choice`/`Score`/`Boolean`/`Box` + 校准概率 + 异常自动降级）；完成 ManimCE Prompt 模板与 Planner（含 `retrieval_queries`）/Coder/Repair 解析 | 单元测试通过 LLM 代码/JSON 解析、重试逻辑与 Jev 结构化决策调用 |
| **S4**<br>Day 5~6 | 搭建临时 CLI 跑通单分镜流水线（并发安全与超时校验），补齐 `internal/sandbox` 与 `internal/agent` 单元测试并过 `go test -race` | 跑通**无状态上下文压缩**局部修复（仅传最新代码 + 最新清洗 Traceback，上限 3 轮防死循环） | 连续跑 5 个科普题（冒泡/二分/勾股/链表/栈），首错可自动修好并产出可播放 MP4 |

---

### Week 2（Day 7 ~ 12）：Go 高并发后端骨架 × 路由、风控与两阶段渲染对齐

| 冲刺 | Go 后端工程轨道 | Agent / 模型与规则轨道（同步接入） | 联合验收标准 |
| :--- | :--- | :--- | :--- |
| **S5**<br>Day 7~8 | 实现 `internal/repo/pg.go`（`pgxpool` 连接池、4 表 CRUD、带前置条件乐观锁防并发写脏状态）与 `internal/repo/minio.go`（流式上传 + 浏览器直连 Presigned URL） | 同步落地 `trace_logs` 全链路 Token/耗时自动落库与 `scene_jobs` 分镜短期记忆读写（含 `injected_memory_ids` 归因字段） | 单测验证非法状态跃迁被乐观锁拦截；MinIO 签名 URL 浏览器可直接播放 |
| **S6**<br>Day 9~10 | 实现 `internal/media/ffmpeg.go`（等距抽 3~5 帧 480p + `concat` 无损拼接）与 `internal/orchestrator/dag.go`（`errgroup` + 有界信号量控容器并发数、`-ql → -qh` 两阶段状态机、断点续传） | 接入 Planner 多分镜拆解，**同步接入 Jev 分镜难度路由（`Choice/Score`）**：高置信 `SIMPLE` 派轻量小模型，灰区/复杂派强模型 | 输入“快速排序”，日志打印各分镜 Jev 难度置信度与分流结果，4 分镜两阶段并发出片且容器数不超上限 |
| **S7**<br>Day 11 | 实现 `internal/queue/redis_stream.go`（先落 PG 再 `XADD`、`XREADGROUP`/`XACK`、`XPENDING+XCLAIM` 崩溃接管与幂等）；实现 `internal/api`（REST + SSE 首连快照 + Pub/Sub 增量 + 15s 心跳 + 断连退订防泄漏）与 `web/index.html` | 标准化各 Agent 阶段进度事件（拆镜/模型分流/修错轮次/渲染状态）接入实时 SSE 推送 | 浏览器实时看各分镜进度；刷新页面重连 SSE 不丢状态；关闭页面后订阅协程立刻释放 |
| **S8**<br>Day 12 | 实现 `internal/governance`（Redis Lua 滑动窗口限流 + `atomic.Int64` 单任务 Token 熔断）；实现取消链路（`runningTasks` Map + Redis `cancel:*` 强杀活跃容器）；实现孤儿容器定时 GC 与 `SIGINT/SIGTERM` 优雅退出 | **同步接入 Jev 入口语义风控（安全/注入/业务范围）+ 意图路由（`NEW_VIDEO`/`EDIT_SCENE`/`UNSUPPORTED`）**，落地 `EDIT_SCENE` 直接读 `scene_jobs` 局部重修与重拼 | 恶意/超纲输入秒拒；`EDIT_SCENE` 只重跑单分镜；渲染中点“取消” 1 秒内 `docker ps` 归零；连点触发 429 |

---

### Week 3（Day 13 ~ 18）：视觉质检 × 混合检索精排 × 三层自进化闭环

| 冲刺 | Go 后端工程轨道 | Agent / 模型与规则轨道（同步接入） | 联合验收标准 |
| :--- | :--- | :--- | :--- |
| **S9**<br>Day 13~14 | 在 `Orchestrator` 低清通过节点接入并发抽帧与视觉质检状态流转（与编译修错共享 3 轮上限、统一走预算熔断与 `trace_logs` 记录） | 实现 `internal/agent/vlm.go`，**同步接入 Jev 视觉前置门控（`Boolean + Box`）**：置信度 `> 0.9` 直接跳过 VLM 进高清；灰区/瑕疵带 `Box` 坐标交 VLM 返回结构化 JSON 驱动 Repair 局部修错 | 干净画面高置信直接跳过 VLM；刻意制造文字重叠能被 Jev 拦下并由 VLM+Repair 自动修好 |
| **S10**<br>Day 15~16 | 实现 `internal/memory/retriever.go`：并发执行 PostgreSQL **`pgvector` 向量检索 + `tsvector` 全文检索**，Go 层做 **RRF 融合 Top-10**，并将最终注入 ID 写入 `scene_jobs.injected_memory_ids` | 接入 Embedding 客户端 + **Jev 记忆精排过滤（Top-10 → Top-3）** + `internal/agent/context.go` 标准化上下文组装与 Token 预算截断；将“是否命中高分 Verified Skill”联动回 S6 的 Jev 分镜难度路由 | 精确 Manim API 词与自然语言语义均能稳定召回；命中现成 Skill 的中等分镜自动降级走小模型 |
| **S11**<br>Day 17~18 | 任务完成异步调度协程（独立 `ctx` 不阻塞出片、带并发上限与 panic 恢复）；实现 `internal/memory/scorer.go` 在分镜结束时回写 `hit_count`/`success_count` 与拉普拉斯平滑 `score`，低分自动下线 | **同步接入 Jev 复盘门控（`Boolean`）**过滤一次性低级笔误 → **Reflector Agent** 对比初版失败与终版通过代码提炼 `ANTI_PATTERN` / `SKILL` → 向量相似度去重入库 | 连续跑 10 个同类题后，一次性笔误被拦截，有效规则沉淀入库并命中；单测验证误导规则连续 5 次拉低通过率自动下线 |

---

### Week 4（Day 19 ~ 24）：离线消融评测 × Go 压测验收 × 求职封版

| 冲刺 | Go 后端工程轨道 | Agent / 模型与规则轨道（同步接入） | 联合验收标准 |
| :--- | :--- | :--- | :--- |
| **S12**<br>Day 19~21 | 实现 `cmd/eval/main.go`：通过 Feature Flag 自动切换 5 组实验开关并发批跑同款 `Orchestrator`，SQL 聚合 `trace_logs` 与 `scene_jobs` 自动生成 Markdown/CSV 评测报表 | 编写 `bench/topics.json`（25 题分层科普题，区分沉淀轮次与未见测试子集防数据泄漏），完成 5 组消融全量实测 | 一键跑完 5 组消融实验并产出真实量化对比表 |
| **S13**<br>Day 22~23 | 全库跑 `go test -race ./...`；开启 `pprof` 模拟并发提交 10 任务 + 随机中断取消 + 频繁开关 SSE，验证 Goroutine 回落无泄漏、零孤儿容器、零 `/tmp` 残留、Kill Worker 后 Redis Stream `XCLAIM` 自动接管 | 验证 Jev / VLM 断网或超时时的自动降级兜底策略，确保主流程仍能稳定完成视频交付 | 压测零竞态、零协程泄漏、零孤儿容器；降级链路全通过 |
| **S14**<br>Day 24 | 完善 `README.md`（架构图、一键启动、压测数据）与 `DEVLOG.md`（沉淀 3~5 个排错故事） | 在 `README.md` 填入 5 组真实消融表、2~3 个生成科普视频 GIF，将真实数据回填简历模板 | 仓库文档完整封版，所有简历数据可溯源复现 |

---

## 四、核心数据模型与五组消融评测模板

### 1. PostgreSQL (`pgvector`) 4 张核心表
* **`video_tasks`**：`id`, `user_id`, `topic`, `status`, `total_tokens`, `video_url`, `error_msg`, `created_at`, `updated_at`
* **`scene_jobs`**：`id`, `task_id`, `scene_idx`, `script`, `code`, `status`, `repair_rounds`, `vlm_passed`, `vlm_feedback`, `preview_url`, `hd_url`, `injected_memory_ids`
* **`evolution_memories`**：`id`, `mem_type` (`ANTI_PATTERN`/`SKILL`), `title`, `content`, `content_tsv` (`tsvector`), `embedding` (`vector(1536)`), `hit_count`, `success_count`, `score`, `is_active`, `created_at`
* **`trace_logs`**：`id`, `task_id`, `scene_idx`, `agent_role`, `model_name`, `prompt_tokens`, `completion_tokens`, `latency_ms`, `success`, `created_at`

### 2. 五组消融评测数据表（S12 实测填入）

| 实验组 | Pass@1 (首次通过率) | 最终成功率 | 平均修复轮次 | VLM 视觉瑕疵率 | 平均端到端耗时 | 单视频平均 Token / VLM 次数 |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: |
| 1. Baseline（纯 LLM 直出） | `[待填]` | `[待填]` | 0 | `[待填]` | `[待填]` | `[待填]` |
| 2. + 沙箱 Traceback 自修复 | `[待填]` | `[待填]` | `[待填]` | `[待填]` | `[待填]` | `[待填]` |
| 3. + VLM 关键帧视觉质检 | `[待填]` | `[待填]` | `[待填]` | `[待填]` | `[待填]` | `[待填]` |
| 4. + PG 混合检索与三层自进化 | `[待填]` | `[待填]` | `[待填]` | `[待填]` | `[待填]` | `[待填]` |
| 5. + Jev 快慢思考路由与门控（最终版） | **`[待填]`** | **`[待填]`** | **`[待填]`** | **`[待填]`** | **`[待填]`** | **`[待填]`** |

---

## 五、全流程封版总 Checklist

- [ ] **S1~S4（Week 1）**：底座基础设施 + 无网强杀沙箱 + LLM/Jev 双引擎客户端 + 单 Scene 自修复闭环跑通
- [ ] **S5~S8（Week 2）**：PG 乐观锁 + MinIO 预签名 + DAG 两阶段渲染 + Jev 大小模型路由 + Redis Stream/SSE + Jev 入口风控/意图路由 + 级联取消与优雅退出跑通
- [ ] **S9~S11（Week 3）**：Jev+VLM 视觉门控 + PG 混合检索/Jev 精排/Skill 联动 + Jev 复盘门控/Reflector 沉淀/拉普拉斯打分淘汰跑通
- [ ] **S12~S14（Week 4）**：25 题五组消融实测 + `go test -race` / `pprof` 防泄漏零孤儿容器压测 + README/GIF/简历定稿
