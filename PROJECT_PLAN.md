# `agent-manim` 完整开发计划 v2.0（Go 后端工程 × Agent 能力 × 确定性纵深质检）

> **核心定位**：95%+ 纯 Go 高并发控制面 + Docker 无网限资源沙箱 + **确定性几何/媒体硬校验** + Jev/LLM/VLM 快慢思考协同 + 三层自进化科普视频生成平台  
> **技术栈**：Go · Gin (SSE) · Redis (Stream / PubSub / Lua) · PostgreSQL (`pgvector` + `tsvector`) · Docker (ManimCE + 轻量几何探针) · FFmpeg · MinIO · LLM / VLM / Embedding / Jev  
> **配套架构与详细设计**：[macro_architecture.html](file:///e:/project/agent-manim/macro_architecture.html) · [docs/AGENT_PIPELINE_DESIGN.md](file:///e:/project/agent-manim/docs/AGENT_PIPELINE_DESIGN.md) · [DEVLOG.md](file:///e:/project/agent-manim/DEVLOG.md)

---

## 一、开发总原则、v2.0 升级点与推荐 Go 依赖

### 1. 四条工程铁律
1. **双轨同步，随建随接**：每一阶段 Go 后端模块与对应 Agent/模型/规则能力同步落地（不把 Jev、风控、路由、检索、确定性审计拖到后期返工）。
2. **全链路 Feature Flag 可开关、可降级**：确定性审计 / Jev / VLM / 混合检索 / 自进化 / 可选 TTS 全部支持配置开关，既支撑 6 组消融评测，也在上游抖动时自动降级保底。
3. **每步必测竞态与泄漏**：并发、限流、状态机、沙箱模块写完必跑测试与竞态检查（Linux/CI 环境 `go test -race ./...`），所有外部调用必带 `context.Context` 与超时。
4. **全程维护 `DEVLOG.md`**：记录真实排错、压测与调优过程，沉淀面试素材。

### 2. v2.0 关键设计升级（零新表、零新中间件）
* **结构化分镜契约（`SceneSpec`）**：Planner 输出强类型分镜 JSON（存入现有 `scene_jobs.script`），包含 `narration`、`visual_plan`、`target_duration_sec`、`retrieval_queries` 及可选 `ground_truth_steps`（关键算法/数学/物理真值轨迹），消除“动画跑通但数值/步骤算错”并建立客观时长基线。
* **容器内 Manim 几何布局探针（L2 确定性防线）**：沙箱低清 `-ql` 渲染时通过约 60 行轻量包装脚本 `manim_probe.py` 采集活跃 `Mobject` 包围盒，输出 `layout_report.json`，**0 Token** 拦截画布安全区越界（`X:[-6.8,6.8], Y:[-3.7,3.7]`）、文本/公式重叠与空屏。
* **FFmpeg 确定性媒体体检 + Contact Sheet 压缩**：`internal/media` 增加时长偏差、`blackdetect` 黑屏与帧差长静止死画面检测；抽帧升级为 `tile=3x2` 带时间码水印的 **1 张 Contact Sheet**，将 VLM 视觉输入 Token 再压降 **60%+** 且增强时序连贯性审查。
* **四级质检漏斗 + 可选 TTS 扩展钩子**：形成 `L0 静态预检 → L1 沙箱编译 → L2 几何/媒体硬审计 → L3 Jev 门控 → L4 VLM 精细质检` 纵深防线；`internal/media` 预留默认关闭的 `ENABLE_TTS` 钩子（先算配音时长再反推分镜时长），不阻塞 4 周主线。

### 3. 核心 Go 依赖与新增 Feature Flag
* **网关与并发**：`gin`、`golang.org/x/sync/errgroup`、标准库 `context` / `sync/atomic` / `log/slog`
* **数据与存储**：`pgx/v5/pgxpool`、`pgvector-go`、`go-redis/v9`、`minio-go/v7`
* **模型通信**：Go 原生 `net/http`（完全掌控超时、重试、取消与 Token 埋点）
* **`internal/config` 增量 Flag**：新增 `EnableDeterministicAudit`（`ENABLE_DETERMINISTIC_AUDIT`，默认 `true`）与 `EnableTTS`（`ENABLE_TTS`，默认 `false`）。

---

## 二、统一项目目录结构

```text
agent-manim/
├── cmd/
│   ├── server/main.go               # Go HTTP/SSE 网关 + Worker 调度 + 优雅退出
│   └── eval/main.go                 # 25 题六组消融自动化评测工具
├── internal/
│   ├── config/                      # 配置与 Feature Flag（含 EnableDeterministicAudit / EnableTTS）
│   ├── api/                         # Gin 路由、SSE 推流（快照+心跳+防泄漏）、取消接口
│   ├── queue/                       # Redis Stream 消费者组（XACK / XPENDING / XCLAIM）
│   ├── governance/                  # Redis Lua 滑动窗口限流、atomic Token 硬熔断、Trace 埋点
│   ├── orchestrator/                # DAG 有界并发、四级质检状态机、-ql/-qh 两阶段、断点续传
│   ├── agent/
│   │   ├── client.go                # OpenAI 兼容客户端（强 LLM + 轻量小模型 + 超时重试）
│   │   ├── decision/jev.go          # Jev (System 1) Decisions API 客户端与降级兜底
│   │   ├── context.go               # 动态上下文组装器与 Token 预算截断
│   │   ├── planner.go               # 结构化 SceneSpec 分镜拆解（含真值轨迹 + 检索词 + 目标时长）
│   │   ├── coder.go                 # 代码生成（消费 SceneSpec + 规范 + Top-3 记忆）
│   │   ├── repair.go                # 无状态局部修复（统一消费 Traceback / 几何报告 / 媒体报告 / VLM JSON）
│   │   ├── vlm.go                   # VLM 视觉质检（看带时间码 Contact Sheet + Jev Box）
│   │   └── reflector.go             # 异步复盘（覆盖编译错、几何越界/重叠、视觉瑕疵三类案例）
│   ├── sandbox/
│   │   ├── runner.go                # Docker 无网限资源沙箱、docker rm -f 强杀、孤儿 GC（已完成）
│   │   ├── parser.go                # 静态预检 + Traceback 裁剪（已完成）
│   │   └── layout.go                # 容器内几何布局探针注入与 layout_report.json 解析
│   ├── media/
│   │   ├── ffmpeg.go                # Contact Sheet 3x2 拼图（带时间码）+ 高清无损拼接
│   │   ├── audit.go                 # 确定性媒体体检（时长偏差 / 黑屏 / 长静止帧差检测）
│   │   └── tts.go                   # [可选 P1] TTS 配音与分镜时长对齐钩子
│   ├── memory/                      # Embedding、PG 混合检索(pgvector+tsvector RRF)、归因打分淘汰
│   └── repo/                        # PostgreSQL 乐观锁状态机仓储 & MinIO 预签名直链
├── migrations/
│   ├── 001_init.sql                 # 4 张核心表 + pgvector HNSW + tsvector GIN 索引（已完成）
│   └── seed_memories.sql            # 冷启动 ManimCE 避坑规范与基础 Skill 语料（已完成）
├── docker/
│   └── manim-sandbox/
│       ├── Dockerfile               # 预装 ManimCE + 中文字体 + 非 root 隔离镜像（已完成）
│       └── manim_probe.py           # ~60 行容器内 Mobject 边界越界与文本重叠探针
├── bench/topics.json                # 25 题分层科普评测集
├── web/index.html                   # 极简 SSE 进度 + Contact Sheet 预览 + 视频播放页
├── docker-compose.yml               # PostgreSQL(pgvector) + Redis 7 + MinIO（已完成）
├── DEVLOG.md                        # 工程踩坑与调优日志
└── go.mod
```

---

## 三、Go 后端 × Agent 双轨对齐执行计划（4 周 · 14 个冲刺 S1 ~ S14）

### Week 1（Day 1 ~ 6）：基础设施、安全沙箱、几何探针、双引擎模型底座与单 Scene 闭环

| 冲刺 | 状态 | Go 后端工程轨道 | Agent / 模型与规则轨道（同步接入） | 联合验收标准 |
| :--- | :---: | :--- | :--- | :--- |
| **S1**<br>Day 1 | ✅ 已完成 | 初始化 `go.mod`、`internal/config`；编写 `docker-compose.yml`（PG16+pgvector / Redis 7 / MinIO）；编写 `migrations/001_init.sql`（4 张核心表 + HNSW/GIN 索引 + 状态乐观锁约定） | 编写 `migrations/seed_memories.sql`（18 条冷启动 ManimCE 避坑与基础 Skill 规则）；设计统一 `FeatureFlags` 配置结构体 | `docker compose up -d` 全绿；建表、索引与全文召回验证通过 |
| **S2**<br>Day 2 | ✅ 已完成 | 构建 `docker/manim-sandbox/Dockerfile` 镜像；实现 `internal/sandbox/runner.go`（独立临时目录、`--network=none`/CPU/内存/PIDs/超时/`managed-by=agent-manim`、`<-ctx.Done()` 立刻 `docker rm -f` 强杀） | 实现 `internal/sandbox/parser.go`（剔除 ANSI/进度条、折叠底层栈帧压缩至 ≤300 字并提取异常签名）+ 危险 Python 语句静态预检 | 单元与伪进程强杀测试全绿；启动 Docker 后通过 `TestDocker*` 实测零孤儿残留 |
| **S3**<br>Day 3~4 | ✅ 已完成 | 1. `internal/config` 补齐 `EnableDeterministicAudit` / `EnableTTS` 开关<br>2. 实现 `internal/agent/client.go`（OpenAI 兼容 HTTP 客户端，管理强 LLM + 轻量小模型；封装 `ctx` 超时、`429/5xx` 指数退避重试、Token/耗时统计回调）<br>3. **实现 `docker/manim-sandbox/manim_probe.py` 与 `internal/sandbox/layout.go`**（`-ql` 渲染自动输出 `layout_report.json` 做画布安全区越界、文本重叠与空屏判定） | 1. **同步实现 `internal/agent/decision/jev.go`**（Jev HTTP Decisions API：`Choice`/`Score`/`Boolean`/`Box` + 校准概率 + 异常自动降级）<br>2. 完成 ManimCE Prompt 模板、**结构化 `SceneSpec` Planner**（含 `narration`/`target_duration_sec`/`retrieval_queries`/`ground_truth_steps`）与 Coder/Repair 解析 | 单元测试通过 LLM/Jev 客户端；用故意出框/重叠的 Manim 测试脚本跑 `-ql`，`layout.go` 0 Token 精准报出越界与重叠对象 |
| **S4**<br>Day 5~6 | 🔜 进行中 | 搭建临时 CLI 跑通单分镜流水线（`L0 静态预检 → L1 沙箱 → L2 几何探针 → 局部修复`），补齐 `internal/sandbox` 与 `internal/agent` 单元测试 | 跑通**无状态上下文压缩**局部修复（仅传最新代码 + 最新清洗 Traceback 或 `layout_report` 诊断，上限 3 轮防死循环） | 连续跑 5 个科普题（冒泡/二分/勾股/链表/伏安法），能自动修好语法错与出框/重叠并产出可播放 MP4 |

---

### Week 2（Day 7 ~ 12）：Go 高并发后端骨架 × 媒体体检/Contact Sheet × 路由与风控对齐

| 冲刺 | Go 后端工程轨道 | Agent / 模型与规则轨道（同步接入） | 联合验收标准 |
| :--- | :--- | :--- | :--- |
| **S5**<br>Day 7~8 | 实现 `internal/repo/pg.go`（`pgxpool` 连接池、4 表 CRUD、带前置条件乐观锁防并发写脏状态）与 `internal/repo/minio.go`（视频与 Contact Sheet 流式上传 + 浏览器直连 Presigned URL） | 同步落地 `trace_logs` 全链路 Token/耗时自动落库与 `scene_jobs` 短期记忆读写（`script` 存 `SceneSpec`、`vlm_feedback` 存统一质量报告 JSONB、`injected_memory_ids` 存归因 ID） | 单测验证非法状态跃迁被乐观锁拦截；MinIO 签名 URL 浏览器可直接播放 |
| **S6**<br>Day 9~10 | 1. **实现 `internal/media/ffmpeg.go` + `audit.go`**：FFmpeg `tile=3x2` 生成带时间码的 Contact Sheet + 确定性媒体体检（时长合理性 / `blackdetect` 黑屏 / 帧差长静止死画面检测）+ `-qh` 无损 `concat` 拼接<br>2. 实现 `internal/orchestrator/dag.go`（`errgroup` + 有界信号量控容器并发数、`-ql → -qh` 两阶段状态机、断点续传） | 接入结构化 `SceneSpec` 多分镜拆解，**同步接入 Jev 分镜难度路由（`Choice/Score`）**：高置信 `SIMPLE` 派轻量小模型，灰区/复杂派强模型 | 输入“快速排序”，日志打印各分镜 Jev 难度置信度、`layout_audit` 与 `media_audit` 结果，4 分镜两阶段并发出片且容器数不超上限 |
| **S7**<br>Day 11 | 实现 `internal/queue/redis_stream.go`（先落 PG 再 `XADD`、`XREADGROUP`/`XACK`、`XPENDING+XCLAIM` 崩溃接管与幂等）；实现 `internal/api`（REST + SSE 首连快照 + Pub/Sub 增量 + 15s 心跳 + 断连退订防泄漏）与 `web/index.html`（展示实时进度 + **Contact Sheet 缩略图** + 成片播放） | 标准化各阶段进度事件（拆镜/模型分流/L1 编译/L2 几何与媒体审计/L3-L4 视觉质检/高清渲染）接入实时 SSE 推送 | 浏览器实时看各分镜进度与 Contact Sheet；刷新页面重连 SSE 不丢状态；关闭页面后订阅协程立刻释放 |
| **S8**<br>Day 12 | 实现 `internal/governance`（Redis Lua 滑动窗口限流 + `atomic.Int64` 单任务 Token 熔断）；实现取消链路（`runningTasks` Map + Redis `cancel:*` 强杀活跃容器）；实现孤儿容器定时 GC 与 `SIGINT/SIGTERM` 优雅退出 | **同步接入 Jev 入口语义风控（安全/注入/业务范围）+ 意图路由（`NEW_VIDEO`/`EDIT_SCENE`/`UNSUPPORTED`）**，落地 `EDIT_SCENE` 直接读 `scene_jobs` 局部重修与重拼 | 恶意/超纲输入秒拒；`EDIT_SCENE` 只重跑目标分镜；渲染中点“取消” 1 秒内 `docker ps` 归零；连点触发 429 |

---

### Week 3（Day 13 ~ 18）：四级视觉质检 × 混合检索精排 × 三层自进化闭环

| 冲刺 | Go 后端工程轨道 | Agent / 模型与规则轨道（同步接入） | 联合验收标准 |
| :--- | :--- | :--- | :--- |
| **S9**<br>Day 13~14 | 在 `Orchestrator` 低清通过节点串起完整 **L2 确定性审计（几何+媒体）→ L3 Jev 门控 → L4 VLM 质检** 流转（与编译修错共享 3 轮上限、统一走预算熔断与 `trace_logs` / `vlm_feedback` 记录） | 实现 `internal/agent/vlm.go`（输入单张 3×2 带时间码 Contact Sheet + Jev `Box` 坐标，输出结构化修改建议 JSON 驱动 Repair）；**同步接入 Jev 视觉前置门控（`Boolean + Box`）**：L2 通过且置信度 `> 0.9` 直接跳过 VLM 进高清 | 故意制造三类缺陷：① 文字出框（L2 几何探针 0 Token 拦下）、② 长时间黑屏/静止（L2 媒体体检 0 Token 拦下）、③ 视觉遮挡/语义不符（L3+L4 拦下并修好）；干净画面高置信跳过 VLM |
| **S10**<br>Day 15~16 | 实现 `internal/memory/retriever.go`：并发执行 PostgreSQL **`pgvector` 向量检索 + `tsvector` 全文检索**，Go 层做 **RRF 融合 Top-10**，并将最终注入 ID 写入 `scene_jobs.injected_memory_ids` | 接入 Embedding 客户端 + **Jev 记忆精排过滤（Top-10 → Top-3）** + `internal/agent/context.go` 标准化上下文组装与 Token 预算截断；将“是否命中高分 Verified Skill”联动回 S6 的 Jev 分镜难度路由 | 精确 Manim API 词与自然语言语义均能稳定召回；命中现成 Skill 的中等分镜自动降级走小模型 |
| **S11**<br>Day 17~18 | 任务完成异步调度协程（独立 `ctx` 不阻塞出片、带并发上限与 panic 恢复）；实现 `internal/memory/scorer.go` 在分镜结束时回写 `hit_count`/`success_count` 与拉普拉斯平滑 `score`，低分自动下线 | **同步接入 Jev 复盘门控（`Boolean`）**过滤一次性低级笔误 → **Reflector Agent** 对比初版失败（含编译错、L2 几何/媒体错、VLM 瑕疵）与终版通过代码提炼 `ANTI_PATTERN` / `SKILL` → 向量相似度去重入库 | 连续跑 10 个同类题后，语法坑与排版避坑规则自动沉淀入库并命中；单测验证误导规则连续 5 次拉低通过率自动下线 |

---

### Week 4（Day 19 ~ 24）：六组离线消融评测 × Go 压测验收 × 求职封版（+ 可选 TTS）

| 冲刺 | Go 后端工程轨道 | Agent / 模型与规则轨道（同步接入） | 联合验收标准 |
| :--- | :--- | :--- | :--- |
| **S12**<br>Day 19~21 | 实现 `cmd/eval/main.go`：通过 Feature Flag 自动切换 **6 组实验开关**并发批跑同款 `Orchestrator`，SQL 聚合 `trace_logs` 与 `scene_jobs` 自动生成 Markdown/CSV 评测报表（含 L2 确定性拦截率） | 编写 `bench/topics.json`（25 题分层科普题，区分沉淀轮次与未见测试子集防数据泄漏），完成 6 组消融全量实测 | 一键跑完 6 组消融实验并产出真实量化对比表 |
| **S13**<br>Day 22~23 | 在 Linux/CI 或 MinGW 环境跑通全库 `go test -race ./...`；开启 `pprof` 模拟并发提交 10 任务 + 随机中断取消 + 频繁开关 SSE，验证 Goroutine 回落无泄漏、零孤儿容器、零 `/tmp` 残留、Kill Worker 后 Redis Stream `XCLAIM` 自动接管 | 验证 Jev / VLM 断网或超时时的自动降级兜底策略（此时 L2 确定性审计仍守住基本画面底线）；*如时间充裕，接入可选 `internal/media/tts.go`（`ENABLE_TTS=true` 时先生成旁白音频并反推分镜时长）* | 压测零竞态、零协程泄漏、零孤儿容器；降级链路全通过 |
| **S14**<br>Day 24 | 完善 `README.md`（架构图、四级质检漏斗、一键启动、压测数据）与 `DEVLOG.md`（沉淀 4~5 个排错故事） | 在 `README.md` 填入 6 组真实消融表、Contact Sheet 对比图与 2~3 个生成科普视频 GIF，将真实数据回填简历模板 | 仓库文档完整封版，所有简历数据可溯源复现 |

---

## 四、核心数据模型与六组消融评测模板

### 1. PostgreSQL (`pgvector`) 4 张核心表（零变更）
* **`video_tasks`**：`id`, `user_id`, `topic`, `status`, `total_tokens`, `video_url`, `error_msg`, `created_at`, `updated_at`
* **`scene_jobs`**：`id`, `task_id`, `scene_idx`, `script`（存结构化 `SceneSpec` JSON）, `code`, `status`, `repair_rounds`, `vlm_passed`, `vlm_feedback`（存统一质量报告 JSONB：`layout_audit`/`media_audit`/`jev_gate`/`vlm_review`）, `preview_url`, `hd_url`, `injected_memory_ids`
* **`evolution_memories`**：`id`, `mem_type` (`ANTI_PATTERN`/`SKILL`/`API_DOC`), `title`, `content`, `content_tsv` (`tsvector`), `embedding` (`vector(1536)`), `hit_count`, `success_count`, `score`, `is_active`, `created_at`
* **`trace_logs`**：`id`, `task_id`, `scene_idx`, `agent_role`, `model_name`, `prompt_tokens`, `completion_tokens`, `latency_ms`, `success`, `created_at`

### 2. 六组消融评测数据表（S12 实测填入）

| 实验组 | Pass@1 (首次通过率) | 最终成功率 | 平均修复轮次 | L2 确定性拦截率 | 最终视觉瑕疵率 | 平均端到端耗时 | 单视频平均 Token / VLM 次数 |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| 1. Baseline（纯 LLM 直出） | `[待填]` | `[待填]` | 0 | — | `[待填]` | `[待填]` | `[待填]` / 0 |
| 2. + 沙箱 Traceback 自修复 | `[待填]` | `[待填]` | `[待填]` | — | `[待填]` | `[待填]` | `[待填]` / 0 |
| 3. + 确定性几何探针 & 媒体体检（0 Token） | `[待填]` | `[待填]` | `[待填]` | **`[待填]`** | `[待填]` | `[待填]` | `[待填]` / 0 |
| 4. + Contact Sheet & VLM 视觉质检 | `[待填]` | `[待填]` | `[待填]` | `[待填]` | `[待填]` | `[待填]` | `[待填]` / `[待填]` |
| 5. + PG 混合检索与三层自进化 | `[待填]` | `[待填]` | `[待填]` | `[待填]` | `[待填]` | `[待填]` | `[待填]` / `[待填]` |
| 6. + Jev 快慢思考路由与门控（最终版） | **`[待填]`** | **`[待填]`** | **`[待填]`** | **`[待填]`** | **`[待填]`** | **`[待填]`** | **`[待填]` / `[待填]`** |

---

## 五、全流程封版总 Checklist

- [x] **S1（Day 1）**：底座基础设施（PG16+pgvector / Redis 7 / MinIO）+ 4 表 DDL + 冷启动避坑库 + Config 骨架
- [x] **S2（Day 2）**：Docker 无网强杀沙箱 + 高危静态预检 + Traceback 裁剪与异常签名提取
- [ ] **S3~S4（Week 1 余下）**：`manim_probe.py` 几何包围盒探针 + LLM/Jev 双引擎客户端 + 结构化 `SceneSpec` Planner + 单 Scene 无状态修错闭环
- [ ] **S5~S8（Week 2）**：PG 乐观锁 + MinIO 预签名 + Contact Sheet 与确定性媒体体检 + DAG 两阶段渲染 + Jev 大小模型路由 + Redis Stream/SSE + Jev 入口风控/意图路由 + 级联取消与优雅退出
- [ ] **S9~S11（Week 3）**：四级质检漏斗（L0 静态 → L1 编译 → L2 几何/媒体 → L3 Jev 门控 → L4 VLM）+ PG 混合检索/Jev 精排/Skill 联动 + 三类案例 Reflector 沉淀与拉普拉斯淘汰
- [ ] **S12~S14（Week 4）**：25 题六组消融实测 + `go test -race` / `pprof` 防泄漏零孤儿容器压测 +（可选 TTS 钩子）+ README/GIF/简历定稿
