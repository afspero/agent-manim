# `agent-manim` 全链路核心设计文档：风控、路由、检索、压缩、编排、沙箱、自进化与评测

> **定位**：本文档详细说明 `agent-manim` 如何在**不堆砌冗余小模型与额外中间件**的前提下，通过 **Go 确定性控制面 + 容器内几何/媒体硬审计 + Jev（System 1 决策模型）+ Docker 安全沙箱 + PostgreSQL（`pgvector` + 全文检索）+ Redis + FFmpeg**，端到端闭环实现风控、路由、结构化分镜与 Query 改写、知识检索、记忆与上下文压缩、DAG 编排、四级纵深质检、三层自进化与离线消融评测。

---

## 总览：组件分工与全链路视图

### 核心设计原则
1. **快慢思考分离**：所有“只需做判断、分类、打分、门控”的节点全部交给 **Jev（System 1 非生成式决策模型）** 毫秒级完成；只有“需要规划、写代码、看图提修改建议、复盘总结”的节点才调用 **LLM / VLM（System 2 生成式大模型）**。
2. **确定性优先**：能用 Go 代码/正则/Redis 做的限流、预算、日志清洗、代码预检，绝不浪费模型 Token。
3. **存储极简**：只用 **PostgreSQL** 一套库同时承担业务状态机、向量检索（`pgvector`）与全文关键词检索（`tsvector`），不额外引入 Elasticsearch 或独立 Rerank 服务。

### 核心能力落地总表

| 能力模块 | 核心实现方式 | 涉及组件 / 表 | 是否新增独立小模型 |
| :--- | :--- | :--- | :---: |
| **风控（Guardrails）** | Go/Redis 硬规则 + Jev 语义门控 + Docker 沙箱隔离 | `internal/governance`、`internal/sandbox`、Redis、Jev | 否 |
| **路由（Routing）** | 入口意图路由（Jev `Choice`）+ 分镜大小模型路由（Jev `Score`）+ VLM 视觉门控（Jev `Boolean/Box`） | `internal/agent/decision`、`internal/orchestrator`、Jev | 否 |
| **结构化分镜与 Query 改写** | 首次生成由 **Planner 输出 `SceneSpec` JSON**（含 `retrieval_queries`、目标时长、可选真值轨迹）；修复阶段由 **Go 正则清洗 Traceback / 确定性审计报告** 提取错误特征 | `internal/agent/planner`、`internal/sandbox`、`internal/media` | 否 |
| **知识检索** | PostgreSQL 混合粗召回（`pgvector` 向量 + `tsvector` 全文 → RRF 融合 Top-10）+ Jev 精排过滤 Top-3 | `internal/memory`、`evolution_memories`、Embedding、Jev | 否 |
| **记忆读取与上下文压缩** | 无状态分镜隔离 + Traceback 裁剪 + 记忆预算截断 + **3×2 Contact Sheet 拼图压缩**，避免多轮对话滚雪球 | `scene_jobs`、`evolution_memories`、`internal/media` | 否 |
| **四级纵深质检（0 Token 优先）** | L0 静态预检 → L1 编译渲染 → **L2 确定性几何探针 + FFmpeg 媒体体检** → L3 Jev 门控 → L4 VLM 精查 | `internal/sandbox/layout`、`internal/media/audit`、`internal/agent/vlm` | 否 |
| **DAG 编排与两阶段渲染** | Go `errgroup` + 有界信号量并发、`-ql → -qh` 两阶段状态机、断点续传、`context` 级联取消 | `internal/orchestrator`、`video_tasks`、`scene_jobs` | 否 |
| **Docker 安全沙箱** | 一次性无网限资源容器（CPU/内存/PIDs/超时）、非 root 运行、取消/超时 `docker rm -f` 强杀、低清内置几何探针 | `internal/sandbox`、`docker/manim-sandbox/` | 否 |
| **三层自进化闭环** | 短环多路局部修错 + 中环 Jev 门控/Reflector 异步沉淀（覆盖编译/几何/视觉三类）+ 长环 `hit/success` 归因打分淘汰 | `internal/memory`、`internal/agent/reflector` | 否 |
| **离线消融评测** | 固定 25 题 **6 组开关对照实验**，自动汇总 Pass@1、修复轮次、L2 拦截率、瑕疵率、耗时与 Token 成本 | `cmd/eval`、`bench/topics.json`、`trace_logs` | 否 |

### 全链路交互图

```mermaid
flowchart TD
    Req["用户请求 (科普主题 / 修改指令)"] --> G1["1. 硬风控: Go参数校验 + Redis限流 + 预算检查"]
    G1 --> G2["2. 语义风控 & 意图路由 (Jev Boolean + Choice)"]
    G2 -- "违规 / 不支持" --> Reject["秒级拦截返回"]
    G2 -- "EDIT_SCENE 局部修改" --> ShortMem["读 scene_jobs 短期记忆 -> 局部 Repair"]
    G2 -- "NEW_VIDEO 新建任务" --> Planner["3. Planner 输出结构化 SceneSpec (真值轨迹 + 检索词 + 目标时长)"]

    Planner --> ModelRoute["4. 大小模型路由 (Jev Choice/Score: 简单->小LLM / 复杂->强LLM)"]
    Planner --> Hybrid["5. 混合知识检索 (PG pgvector向量 + tsvector全文 -> RRF Top-10)"]
    Hybrid --> MemFilter["6. 记忆精排过滤 (Jev Score/Boolean -> Top-3)"]

    ModelRoute --> Ctx["7. 动态上下文组装 (规范 + SceneSpec + Top-3避坑/Skill)"]
    MemFilter --> Ctx
    Ctx --> Coder["8. Coder 生成 Manim 代码"]
    Coder --> StaticCheck["9. L0 静态预检 + L1 Docker 无网沙箱 (-ql + 几何探针)"]

    StaticCheck -- "报错: 正则提取 Traceback -> 二次查避坑库" --> Repair["Repair 局部重修 (<=3轮)"]
    Repair --> StaticCheck
    StaticCheck -- "低清成功" --> DetAudit["10. L2 确定性审计 (0 Token: 几何越界/重叠 + FFmpeg 黑屏/静止/时长)"]
    DetAudit -- "命中硬伤: 坐标/时长诊断" --> Repair
    DetAudit -- "通过: FFmpeg 拼 3x2 Contact Sheet" --> VLMGate["11. L3 Jev 视觉门控 (Boolean + Box)"]
    VLMGate -- "高置信无瑕疵 (>0.9)" --> HQ["并发高清 -qh + FFmpeg 拼接"]
    VLMGate -- "灰区或疑似瑕疵" --> VLM["12. L4 VLM 详细质检 (单图 Contact Sheet)"]
    VLM -- "有瑕疵" --> Repair
    VLM -- "通过" --> HQ
```

---

## 一、风控体系（Guardrails）：三道防线

风控按**“入口拦截 → 语义判别 → 执行隔离”**分层落地，越靠前成本越低：

### 1. 第一道：入口硬规则与流量治理（Go + Redis，0 Token 消耗）
* **基础校验**：在 Gin 网关拦截空输入、超长文本、明显非法字符与基础敏感词。
* **用户限流**：基于 Redis（ZSet + Lua 滑动窗口或令牌桶）限制单用户单位时间提交任务数，防止恶意刷接口。
* **Token 预算熔断**：`internal/governance` 在每次 LLM/VLM 调用后累加 `video_tasks.total_tokens`，达到单任务硬上限（如 50k Tokens）立刻触发 `context.Cancel()` 终止任务。

### 2. 第二道：入口语义风控（Jev `Boolean`，毫秒级）
* 对通过硬规则的请求，调 Jev Decisions API 做快速二分类判定：
  * 是否包含涉黄/涉政/恶意安全指令或 Prompt Injection 尝试；
  * 是否属于 Manim 科普动画可表达范畴（过滤“帮我写抢票脚本”、“生成真人电影”等离谱请求）。
* **概率阈值策略**：违规置信度 `>= 0.8` 直接拒绝；灰区按保守策略提示用户重新描述科普主题，不把垃圾请求放进 Redis Stream 队列。

### 3. 第三道：执行期代码安全（Go 静态预检 + Docker 沙箱兜底）
* **静态预检**：Coder/Repair 产出 Python 代码后，进容器前先由 Go 正则快速扫描明显高危调用（如 `os.system`、`subprocess`、`socket`、`urllib`、`open('/etc` 等），命中直接打回重修。
* **Docker 隔离沙箱（终极防线）**：容器强制配置 `--network=none`（彻底断网）、`--cpus`、`--memory`、`--pids-limit`（防 Fork 炸弹）以及超时强杀 `docker rm -f`，即使 LLM 写出死循环或异常代码也无法逃逸影响宿主机。

---

## 二、路由机制（Routing）：两级路由 + 视觉门控

系统里所有需要“分流做决定”的地方统一封装在 `internal/agent/decision`（调用 Jev HTTP Decisions API），依托**校准置信度（Confidence）**做可控路由：

### 1. 入口意图路由（Jev `Choice`）
将用户请求分流到 3 条执行路径，避免任何输入都傻跑全套重型 DAG：
* `NEW_VIDEO`：新建完整科普视频任务 → 进入 Planner 拆镜与完整 DAG。
* `EDIT_SCENE`：对已有任务做局部微调（如“把第 2 幕公式调小一点”）→ 直接从 `scene_jobs` 读取对应分镜短期记忆，跳过 Planner，只触发单分镜 Repair 与重新拼接。
* `UNSUPPORTED`：非科普/无法用 Manim 表达的请求 → 直接返回引导话术。
* **灰区兜底**：若最高概率 `< 0.7`，默认按 `NEW_VIDEO` 或提示用户确认，保证不误杀正常请求。

### 2. 分镜难度评估与大小模型路由（Jev `Choice / Score`）
Planner 拆出 3~6 个分镜后，不同分镜难度差异极大，逐个由 Jev 毫秒级定级：
* **低难度（`SIMPLE`）**：如片头标题、纯文字概念定义、简单列表展示 → 路由给**轻量小模型（如 mini / flash 档）**写代码，快且便宜。
* **高难度（`COMPLEX`）**：如红黑树旋转、矩阵变换、3D 坐标系、多元素动态联动 → 路由给**强推理大模型**写代码，保首次通过率（Pass@1）。

### 3. 四级纵深视觉质检与前置门控（L2 确定性审计 → L3 Jev 门控 → L4 VLM）
低清 `-ql` 渲染通过后，不直接把大量散图扔给昂贵的 VLM，而是按“**零成本确定性硬校验 → 毫秒级 Jev 门控 → 慢思考 VLM**”逐级漏斗过滤：
1. **L2 确定性硬审计（0 Token，`<0.5s`）**：
   * **容器内几何布局探针（`manim_probe.py` + `internal/sandbox/layout.go`）**：在 `-ql` 渲染采样时刻与结尾帧读取活跃 `Mobject` 包围盒，输出 `layout_report.json`，直接判定：
     * 是否超出 Manim 16:9 画布安全区 `X:[-6.8, 6.8], Y:[-3.7, 3.7]`；
     * 同屏文字/公式（`Text`/`MathTex`/`Tex`）包围盒是否发生显著重叠；
     * 关键时刻是否存在空屏（`mobjects == 0`）。
   * **FFmpeg 确定性媒体体检（`internal/media/audit.go`）**：通过 `ffprobe` 与轻量帧分析检查时长是否严重偏离 `SceneSpec.target_duration_sec`、`blackdetect` 异常黑屏、以及间隔帧像素差分检测超长静止死画面。
   * 只要 L2 命中明确硬伤（越界、文本重叠、大段黑屏/静止），**直接返回结构化坐标与时段诊断给 Repair Agent，0 次 VLM 调用**。
2. **L3 视觉质检前置门控（Jev `Boolean + Box`）**：
   * L2 通过后，由 `internal/media/ffmpeg.go` 将等距抽样的 6 帧拼成 **1 张带时间码水印的 3×2 Contact Sheet（1280×720）**，送入 Jev 初筛：
   * 判定无瑕疵且置信度 **`> 0.9`** → **直接跳过 VLM**，进入高清渲染阶段。
3. **L4 VLM 精细质检（仅灰区 / 疑似瑕疵）**：
   * 置信度落在灰区（`0.5 ~ 0.9`）或判定有瑕疵 → 将单张 Contact Sheet 和 Jev 标出的疑似 `Box` 坐标一起交给 **VLM**，输出结构化修改建议 JSON 喂给 Repair Agent。

---

## 三、Query 改写（Query Rewriting）：零额外模型开销

本系统不额外引入独立的 Query 改写小模型，而是按“生成前”和“修复时”两个真实检索时机分别处理：

### 1. 首次生成前：由 Planner 输出结构化 `SceneSpec`（含真值轨迹与 `retrieval_queries`）
用户原始输入很短（例如“冒泡排序”），直接拿它写代码既容易查不准经验库，也容易出现“动画很炫但数值/步骤算错”或时长失控。我们在 Planner 的结构化 JSON Schema 中要求每个分镜输出标准 `SceneSpec`（序列化存入 `scene_jobs.script`，不新增表）：

```json
{
  "scene_idx": 2,
  "title": "相邻元素比较与交换",
  "narration": "第一轮比较 5 和 3，左侧更大因此执行交换，数组变为 [3, 5, 8, 2]。",
  "visual_plan": "高亮索引 i 和 i+1 的柱状块，若左侧更大则执行弧线交换动画，并在下方显示中文说明。",
  "target_duration_sec": 8.0,
  "ground_truth_steps": ["[5, 3, 8, 2] -> 比较 (5,3) 交换 -> [3, 5, 8, 2]"],
  "retrieval_queries": [
    "数组柱状图高亮与元素交换动画 Skill",
    "Manim 中文标题防重叠与缩放排版避坑"
  ]
}
```

* **优势**：**0 次额外 API 调用、0 额外延迟**；既提供精准代码检索词，又用 `ground_truth_steps` 约束科学/算法真值，并用 `target_duration_sec` 为后续 L2 媒体体检（及可选 TTS 对齐）提供客观基线。

### 2. 短环修复时：由 Go 确定性规则提取错误特征
当低清渲染失败或 L2 确定性审计未通过时，不需要调 LLM 去“改写报错日志”：
* **编译/运行报错**：`internal/sandbox/parser.go` 先清洗 ANSI 转义符，再用正则精确截取 **Python 异常类型 + 核心报错行 + 触发的 Manim API 名称**（如 `TypeError: MathTex.__init__() got an unexpected keyword argument 'font'`）。
* **L2 几何/媒体硬伤**：`internal/sandbox/layout.go` 与 `internal/media/audit.go` 直接生成结构化错误签名（如 `L2_OUT_OF_BOUNDS`、`L2_TEXT_OVERLAP`、`L2_STILL_FRAME`）及具体对象/时间段，精准检索 `evolution_memories` 中对应的排版与节奏避坑规则。

---

## 四、知识检索（Knowledge Retrieval）：PG 混合检索 + Jev 精排

### 1. 检索范围界定
* **必检知识（`evolution_memories`）**：
  * **冷启动语料**：ManimCE 高频易错 API 规范、中文 XeLaTeX/字体配置、防文字重叠与画布边界安全规则。
  * **动态沉淀语料**：Reflector 跨任务提炼出的 `ANTI_PATTERN`（避坑规则）与 `SKILL`（验证过的可复用动画代码模板）。
* **科普学科知识（默认不外挂）**：算法/数学/AI 基础科普知识，强 LLM 本身参数知识已足够准确；仅在后续扩展“上传论文 PDF / 私有讲义生成视频”时，再将文档切片入库检索。

### 2. 两阶段检索流水线

#### Stage 1：PostgreSQL 混合粗召回（Hybrid Search → Top-10）
为什么不能只用向量检索？因为代码场景存在大量精确符号（如 `TransformMatchingTex`、`VGroup`、`NumberPlane`），纯向量有时会漏掉精确词匹配。因此利用 PostgreSQL 同时做两路召回并用 **RRF（倒数排名融合）** 合并：
1. **向量路（语义匹配）**：使用 `pgvector` 计算 `embedding <=> $query_vec` 余弦距离（仅限 `is_active = true` 且 `score >= min_threshold`），取 Top-10。
2. **全文路（关键词精确匹配）**：使用 PostgreSQL 原生 `tsvector` / `plainto_tsquery` 匹配 `title` 与 `content`，取 Top-10。
3. **RRF 融合**：对两路结果按 `1 / (k + rank_vec) + 1 / (k + rank_fts)`（常取 `k = 60`）合并排序，去重后输出候选 Top-10。

#### Stage 2：Jev 毫秒级精排过滤（Top-10 → Top-3）
* 将当前分镜脚本与候选 Top-10 记忆/Skill 一起送入 **Jev（`Score / Boolean`）**，评估每条候选对“写好当前分镜代码”的实际相关性。
* 只保留高于相关性阈值的前 **Top-3**（例如最多 2 条避坑规则 + 1~2 个 Skill 代码模板），既控制上下文长度省 Token，又避免无关经验干扰 Coder。

---

## 五、记忆读取与上下文压缩（Memory & Context Compression）

系统将记忆明确拆分为**短期工作记忆**与**长期语义记忆**，全部托管在 PostgreSQL 中：

### 1. 短期工作记忆（`scene_jobs` 表 —— 单任务内有效）
* **读取时机**：
  * 短环 Repair 修复某出错分镜时，只读取该分镜的结构化 `script`（`SceneSpec`）、最新 `code`、`repair_rounds` 与统一质量报告 `vlm_feedback`（JSONB 内含 `layout_audit` / `media_audit` / `jev_gate` / `vlm_review`，**不拉取其他无关分镜代码**，保持上下文干净）。
  * 任务中途失败断点续传或用户发起 `EDIT_SCENE` 局部修改时，直接从 `scene_jobs` 恢复已完成分镜的 `hd_url` 与代码。
* **关键字段 `injected_memory_ids`**：每次 Coder 生成某分镜代码时，把本次注入进 Prompt 的 Top-3 长期记忆 ID 数组写入该字段，供后续闭环归因。

### 2. 长期语义记忆与 Skill（`evolution_memories` 表 —— 跨任务进化）
按 `mem_type` 分为两类：
* **`ANTI_PATTERN`（避坑记忆）**：记录具体触发条件、错误现象与正确替代写法。
* **`SKILL`（可复用动画技能）**：记录经过真实渲染且 VLM 验货通过的可复用 Manim 代码组件模板。

### 3. 动态上下文组装（Context Engineering）
Go 编排器在调用 Coder / Repair 前，按固定模板实时拼装精简 Prompt，不保留冗长聊天历史：

```text
[System] ManimCE 基础编码规范 + 画布安全边界约定 + 输出格式要求
[Memory - Anti-Patterns] (Jev 精排后的 Top-K 避坑规则)
[Memory - Verified Skills] (Jev 精排后的可复用动画代码模板)
[Task - Current Scene] 当前分镜脚本 + 预期动画效果
[Feedback - 仅 Repair 阶段注入] 上一版代码 + 清洗后 Traceback / VLM 视觉瑕疵 JSON
```

### 4. 上下文压缩策略（Context Compression）
在多轮代码修复与多模态质检中，如果不做压缩，Token 消耗和模型“注意力分散”会迅速恶化。系统采用 **4 层零模型开销的确定性压缩**：

1. **无状态分镜隔离（砍掉多轮对话历史）**：
   * Repair 修复第 2、3 轮时，**绝不把第 1 轮失败的旧代码、旧报错和对话历史一直往后追加**，而是永远只保留**“当前最新代码 + 最新一轮清洗后的报错/视觉反馈”**，将单次请求上下文长度锁死在常量级 `O(1)`。
   * 各个分镜之间彼此隔离，写第 3 个分镜时不塞入第 1、2 个分镜的完整代码，只给 Planner 的全局大纲摘要。
2. **Traceback 确定性裁剪压缩**：
   * Manim 容器报错日志动辄 150~300 行（包含进度条、ANSI 颜色码、Python/Cairo/Manim 内部框架栈）。
   * Go 沙箱层先剔除 ANSI 转义字符与进度条噪声，折叠第三方库栈帧，**只保留用户脚本报错行号 + 异常类型 + 上下文 3 行代码**，通常把 3,000+ 字符日志压缩到 300 字符以内。
3. **记忆与 Skill 预算截断**：
   * 经 RRF Top-10 → Jev 精排 Top-3 后，再对注入区设硬 Token 上限（如总计不超过 1,200 Tokens）；Verified Skill 只存精简的核心动画函数骨架，不存整份冗余脚本。
4. **多模态视觉 Contact Sheet 拼图压缩**：
   * 不直接上传整段视频或多张散图给 VLM，而是先由 L2 确定性审计过滤显性几何越界/重叠/黑屏/长静止画面；通过后再由 FFmpeg `tile=3x2` + 时间戳水印把 6 张关键帧拼成 **1 张 Contact Sheet（1280×720）** 配合 Jev `Box` 送检，视觉输入 Token 相比多图上传再降 **60%+**，且模型更容易发现跨帧时序冲突。

---

## 六、Go DAG 编排与两阶段渲染流程（Orchestration）

`internal/orchestrator` 是整套系统的“总导演”，负责任务状态机流转、分镜并发调度、两阶段渲染与级联取消。

### 1. 任务状态机与两阶段管线

```mermaid
stateDiagram-v2
    [*] --> PENDING: Gin 入库 + 投递 Redis Stream
    PENDING --> PLANNING: Orchestrator 消费任务
    PLANNING --> RENDERING_QL: Planner 拆镜完成 -> 多分镜并发
    RENDERING_QL --> RENDERING_QL: 报错/VLM瑕疵 -> 局部 Repair (<=3轮)
    RENDERING_QL --> RENDERING_QH: 全部分镜低清(-ql) + 视觉质检通过
    RENDERING_QH --> MERGING: 并发高清(-qh)渲染完成
    MERGING --> DONE: FFmpeg 无损拼接 + 上传 MinIO
    PENDING --> CANCELED: 用户取消 / 超时
    PLANNING --> CANCELED: context.Cancel()
    RENDERING_QL --> CANCELED: 强杀活跃容器
    RENDERING_QH --> CANCELED: 强杀活跃容器
    RENDERING_QL --> FAILED: 超最大修复轮次 / 预算熔断
```

### 2. 核心编排机制
* **有界并发 DAG（`errgroup` + 信号量）**：Planner 拆出 N 个分镜后，Go 使用 `errgroup.WithContext(ctx)` 启动并发协程，并通过带缓冲 Channel 信号量（如 `sem := make(chan struct{}, 4)`）限制同时运行的 Docker 容器上限，防止单机 CPU/内存打满导致 OOM。
* **两阶段渲染降本提速（+ 可选 TTS 扩展钩子）**：
  * **阶段一（校验修复）**：全部使用低清参数 `-ql`（480p 15fps）并开启容器内几何探针，单次渲染压到秒级，用来跑通语法校验、L2 几何/媒体确定性审计与 L3/L4 视觉质检。
  * **阶段二（高清交付）**：只有**全部分镜都质检通过**后，才并发起容器跑 `-qh`（1080p 60fps），再由 FFmpeg `concat` demuxer 无损拼接成最终 MP4 并上传 MinIO，避免为带瑕疵的半成品浪费高清算力。
  * **可选配音扩展（`ENABLE_TTS`，默认关闭）**：预留 `internal/media/tts.go` 钩子；开启后先按 `SceneSpec.narration` 生成旁白并测算真实音频时长，反推分镜目标时长，最终拼接时混流音轨。
* **断点续传与局部重试**：每个分镜状态独立落盘在 `scene_jobs`；重试失败任务或执行 `EDIT_SCENE` 时，编排器自动跳过 `status == HD_DONE` 的分镜，只重跑出错或被修改的分镜。
* **`context.Context` 级联取消全链路**：
  1. 前端点击取消 → Gin 向 Redis Pub/Sub 发布 `cancel:{task_id}`；
  2. Orchestrator 订阅收到信号立刻调用该任务的 `cancel()`；
  3. 挂在子 `ctx` 上的所有 LLM/VLM HTTP 请求立即中断，同时所有正在等待容器退出的沙箱协程收到 `<-ctx.Done()`，立刻执行 `docker rm -f` 强杀容器并更新任务状态为 `CANCELED`。

---

## 七、Docker 安全沙箱执行流程（Sandbox）

LLM 生成的 Python 代码不可信，必须完全隔离在 `internal/sandbox` 调度的一次性容器中运行。

### 1. 镜像与运行环境（`docker/manim-sandbox/Dockerfile`）
* 基于 `manimcommunity/manim` 预装 `fonts-noto-cjk` 与 `fontconfig` 并预建字体缓存，彻底解决中文乱码与渲染时联网下字体问题。
* 使用非 root 用户 `manimuser` 运行，降低容器内提权风险。

### 2. 单次沙箱执行全流程
1. **准备临时工作区**：在宿主机为本次渲染创建独立临时目录 `/tmp/manim/{task_id}_{scene_idx}_{attempt}/`，写入待执行的 `scene.py`。
2. **启动受限一次性容器**：通过 Docker Socket / CLI 启动容器，硬限制以下参数：
   * `--network=none`：彻底断网，杜绝外联或数据泄露；
   * `--cpus="1.5"`、`--memory="2g"`、`--memory-swap="2g"`：防止死循环占满 CPU 或内存泄漏拖垮宿主机；
   * `--pids-limit=64`：防止 Fork 炸弹；
   * 仅挂载本次临时目录到容器 `/manim`，绝不暴露宿主机其他路径。
3. **超时与取消监听**：Go 通过 `select` 同时监听“容器正常退出”、“单次渲染超时（如 `-ql` 30s / `-qh` 120s）”以及“上游 `ctx.Done()`”；任意超时或取消立即异步执行 `docker rm -f <container_id>`，确保零孤儿容器残留。
4. **产物回收、几何探针与日志清洗**：
   * 退出码为 `0`：校验输出 MP4 文件存在且非空，`-ql` 模式下同步读取容器内 `manim_probe.py` 产出的 `layout_report.json` 交给 `internal/sandbox/layout.go` 解析画布越界与文本重叠，返回产物路径并清理容器。
   * 退出码非 `0`：捕获 stdout/stderr，执行 ANSI 清洗与核心 Traceback 提取，交回 Repair Agent，最后清理临时容器。

---

## 八、三层自进化闭环流程（Self-Evolution）

系统通过**短环、中环、长环**三层机制，让平台实现“单次能修好 → 跨任务能记住 → 长期不变脏”：

```mermaid
flowchart LR
    subgraph S1["短环：单任务内四级漏斗自修复"]
        Code["生成代码"] --> QL["L0预检 + L1 Docker -ql 渲染"]
        QL -- "报错 Traceback" --> Fix["Repair 局部修错 (<=3轮)"]
        QL -- "成功" --> Det["L2 确定性审计 (几何探针+媒体体检)"]
        Det -- "越界/重叠/黑屏/长静止" --> Fix
        Det -- "通过 -> Contact Sheet" --> Gate["L3/L4 Jev+VLM 视觉质检"]
        Gate -- "语义/美观瑕疵" --> Fix
        Fix --> QL
    end

    subgraph S2["中环：跨任务经验沉淀"]
        Gate -- "通过并完成任务" --> RGate["Jev 复盘门控 (是否具通用价值)"]
        RGate -- "True" --> Ref["Reflector 异步复盘 (编译/几何/视觉三类修错)"]
        Ref --> Mem[("写入 pgvector: Anti-pattern / Verified Skill")]
    end

    subgraph S3["长环：防记忆污染优胜劣汰"]
        Mem -- "后续任务检索注入" --> Attr["记录 injected_memory_ids 归因"]
        Attr --> Score["更新 hit_count / success_count / score"]
        Score -- "样本>=5 且低于基线" --> Evict["自动 is_active=false 下线淘汰"]
    end
```

1. **短环（单任务内自修复）**：结合编译期 Traceback、L2 确定性几何/媒体硬审计与多模态视觉质检（Jev + VLM）只局部重修出错分镜，设最大轮次上限（3 轮）防死循环烧 Token。
2. **中环（跨任务经验沉淀）**：任务成功后异步触发，先过 **Jev 复盘门控**过滤一次性拼写笔误；有通用价值时由 **Reflector Agent** 对比“最初失败代码 → 编译报错 / L2 几何与媒体诊断 / VLM 瑕疵 → 最终通过代码”，抽象成结构化 `ANTI_PATTERN`（如超长中文标题防出框写法）或可复用 `SKILL`，向量化写入 `evolution_memories`（并做相似度去重合并）。
3. **长环（防“记忆污染”淘汰）**：
   * 每次分镜渲染完成，根据 `scene_jobs.injected_memory_ids` 回写每条注入记忆的 `hit_count += 1`；若该分镜**首次渲染（`repair_rounds == 0`）即一次通过**，则 `success_count += 1`。
   * 按拉普拉斯平滑公式动态计算评分：`score = (success_count + 1.0) / (hit_count + 2.0)`。
   * 当某条记忆累计命中 `hit_count >= 5` 且 `score` 持续低于历史基线时，自动置 `is_active = false` 下线，防止错误或过时规则拉低整体 Pass@1。

---

## 九、自动化消融评测流程（Evaluation）

为避免“凭感觉说效果变好了”，项目内置离线自动化评测工具 `cmd/eval`，用固定题目集做可控消融实验。

### 1. 评测数据集与实验分组
* **固定题目集（`bench/topics.json`）**：覆盖 25 道典型科普主题，按难度分层（基础数据结构如冒泡排序/链表、树与图算法如红黑树/Dijkstra、数学与 AI 概念如矩阵乘法/反向传播/注意力机制）。
* **6 组可控消融开关**（通过 `FeatureFlags` 切换功能开关，保持基座模型与温度一致）：
  1. `Baseline`：纯 LLM 直出代码 + 单次渲染（无修复、无确定性审计、无 VLM、无记忆、无 Jev）。
  2. `+ Traceback 修复`：开启沙箱报错清洗与最多 3 轮局部自修复。
  3. `+ 确定性几何探针 & 媒体体检`：开启 L2 容器内包围盒越界/重叠探针与 FFmpeg 黑屏/静止/时长体检（0 Token 硬拦截）。
  4. `+ Contact Sheet & VLM 视觉质检`：开启 3×2 带时间码 Contact Sheet 与 VLM 精细瑕疵修复。
  5. `+ 自进化记忆库`：开启 `pgvector` 混合检索、Reflector 三类案例沉淀与打分淘汰（记录第 1/2/3 轮进化趋势）。
  6. `+ Jev 快慢思考路由与门控`：开启完整版（Jev 分镜模型路由 + 记忆精排 + VLM 前置门控 + 复盘门控）。

### 2. 自动化流水线与核心指标
1. `cmd/eval` 并发读取 `bench/topics.json`，按组调用与线上完全一致的 `Orchestrator` 管线执行任务。
2. 所有调用明细自动写入 `trace_logs` 与 `scene_jobs`。
3. 跑完后自动 SQL 聚合产出 Markdown/CSV 报表，涵盖 7 项核心指标：
   * **Pass@1（首次渲染通过率）**：无需修复直接一次渲染成功的分镜占比；
   * **最终成功率**：3 轮内产出完整可播放视频的任务占比；
   * **平均修复轮次**：衡量短环试错成本；
   * **L2 确定性拦截率**：在进入 Jev/VLM 之前，由 0 Token 几何探针与媒体体检拦下硬伤的占比；
   * **最终视觉瑕疵率**：低清通过后仍存在重叠/越界/黑屏的比例；
   * **平均端到端耗时** & **单视频平均 Token / VLM 调用次数**（直接验证 L2 确定性审计、Contact Sheet 压缩、两阶段渲染与 Jev 路由/门控的降本提速收益）。
4. **防评测作弊规范**：做自进化评估时，需将“沉淀轮次”与“未见过的测试子集”切分或明确标注跨题泛化收益，避免同一道题原样背答案虚高分数。

---

## 十、常见架构追问速查

* **问：为什么不单独加一个 Rerank 小模型和 Query 改写小模型？**  
  > 记忆精排直接复用 Jev 的毫秒级 `Score/Boolean` 决策能力，原生输出校准概率，省去额外维护 Rerank 服务的成本；Query 改写直接由 Planner 在拆镜 JSON 中顺带输出 `retrieval_queries`（修复阶段由正则提取 Traceback），零额外延迟且更贴合代码生成语境。
* **问：为什么用 PostgreSQL 混合检索，而不是只用 `pgvector`？**  
  > Manim 避坑规则和 Skill 里包含大量精确的类名和参数名（如 `MathTex`、`VGroup`、`TransformMatchingTex`），纯向量检索容易受语义漂移影响；PG 原生 `tsvector` 全文检索 + `pgvector` 向量检索通过 RRF 融合，在不引入 Elasticsearch 的前提下同时兼顾语义召回与精确符号命中。
* **问：Jev 返回的置信度落在灰区（比如 0.65）怎么办？**  
  > 这正是引入校准概率模型的价值所在：按场景设差异化安全兜底——风控灰区保守拦截或引导重写，视觉门控灰区放行给 VLM 做慢思考复核，模型路由灰区默认升级给强模型，确保系统宁可多花少量成本也不降低最终成片质量。
* **问：为什么要在 Jev+VLM 之前再加一层 L2 确定性几何探针和媒体体检？**  
  > 遵循“确定性优先”原则：画布越界、文字包围盒重叠、黑屏和长时间静止属于可精确度量的硬指标，容器内 ~60 行几何探针 + FFmpeg 体检可在 `<0.5s`、0 Token 下直接给出精确坐标与时间段诊断，不仅把大量 VLM 账单挡在门外，修复定位也比纯 VLM 肉眼看图更准确；VLM 则专注处理“语义错配、排版不美观、遮挡复杂图形”等非确定性问题，各司其职。
* **问：用户中途点取消，或者 Go 进程突然崩了，Docker 沙箱变成孤儿容器怎么办？**  
  > 正常取消时，Go 监听 `<-ctx.Done()` 立即触发 `docker rm -f` 强杀对应容器；若 Go 进程自身意外崩溃，所有沙箱容器启动时统一打上 `managed-by=agent-manim` 标签，服务端重启或定时 GC 协程会通过 `CleanupOrphans` 扫描超时残留容器统一清理。
* **问：多轮修复时上下文越来越长怎么控制成本？**  
  > 采用无状态分镜隔离（只保留最新代码 + 最新一轮清洗后的精简 Traceback / 确定性审计诊断 / VLM JSON，绝不堆叠历史失败轮次），同时用正则折叠框架栈帧、Jev 精排限制注入 Top-3 记忆、FFmpeg 将 6 帧合成单张 3×2 带时间码 Contact Sheet，从源头把单次上下文锁死在低成本常量范围。
