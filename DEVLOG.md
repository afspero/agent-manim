# `agent-manim` 工程开发与排错日志（DEVLOG）

> 记录真实踩坑、架构取舍、压测与调优过程。

---

## 2026-12-16 · S1：基础设施、极简表建模与配置骨架

### 完成项
- 初始化 Git 仓库并推送到 `github.com/afspero/agent-manim`。
- 验证已有 Manim 沙箱镜像 `agent-manim-sandbox:v1`（Manim Community `v0.22.1`，`manimuser` 非 root，`Noto CJK SC` 中文字体可用，`--network=none` 资源受限运行正常）。
- 编写 `docker-compose.yml`，一键拉起 PostgreSQL 16 (`pgvector`)、Redis 7（开启 AOF 持久化）、MinIO 三件套且全部 `healthy`。
- 落地极简版 `migrations/001_init.sql`（4 张核心表 + `pgvector` HNSW 索引 + `tsvector` GIN 自动生成列索引）与 `migrations/seed_memories.sql`（12 条 `ANTI_PATTERN` + 6 条 `SKILL`），实测 `plainto_tsquery('simple', 'MathTex font')` 精准命中 Top-1。
- 初始化 `go.mod` 与零外部依赖的 `internal/config`（支持 `.env` + 环境变量优先级覆盖 + 启动快速失败校验 + 统一 `FeatureFlags`）。

### 踩坑与架构取舍记录
1. **`minio/minio:latest` 拉取报 `pull access denied`**
   - **现象**：执行 `docker compose up -d` 时 Docker Hub 官方 `minio/minio` 仓库返回 `pull access denied`，同时连带中断了并行拉取的 `pgvector/pgvector:pg16`。
   - **原因**：MinIO 官方已下架 Docker Hub 公共仓库并限制 Quay 匿名拉取。
   - **解决**：替换为社区维护且兼容原版 API/控制台与 `mc` 健康检查的 `pgsty/minio:latest`，重新拉起后 3 容器全部 `Up (healthy)`。
2. **宿主机 `6379` 端口冲突**
   - **现象**：本机已有另一个项目的 `live-house-redis` 容器占用 `0.0.0.0:6379`。
   - **解决**：在 `docker-compose.yml` 与 `internal/config` 中为本项目统一分配独立默认端口（PG `15432`、Redis `16379`、MinIO `19000/19001`），并支持 `.env` 覆盖。
3. **坚持 PostgreSQL 一库三用 + 极简 4 表**
   - 放弃提前引入 Milvus / Qdrant / Weaviate，避免万级经验库场景下维护双写一致性与额外运维成本；同时在 Go 层预留接口隔离与 `evolution_memories.mem_type='API_DOC'`，为后续切换本地 35B 模型补齐 Manim API 知识库留出扩展点。
   - 精简初版 DDL（砍掉触发器、次要索引和冗余 `version` 列），状态机乐观锁改用前置状态条件（`WHERE id=$1 AND status=$2`），逻辑更直观。

---

## 2026-12-17 · S2：Docker 无网限资源沙箱、静态预检与 Traceback 清洗

### 完成项
- 实现 `internal/sandbox/parser.go`：
  - `ValidateCode`：进容器前零开销静态预检，拦截 `os.system`、`subprocess`、`socket`/`urllib`/`requests`、`eval`/`exec`/`__import__`、敏感路径与跨目录 `open()`，同时忽略纯注释行防误报。
  - `ExtractSceneClass`：自动提取脚本中的 `*Scene` 子类名，未命中回退 `MainScene`。
  - `ParseErrorLog`：剔除 ANSI 颜色码、`\r` 进度条与 Manim 横幅噪声，折叠 `site-packages` 底层框架栈帧，将 Traceback 压缩到 ≤ 300 字（按 UTF-8 rune 安全截断），并提取 `ExceptionType`、`LineNumber`、`ManimAPI` 与 `Signature`。
- 实现 `internal/sandbox/runner.go`：
  - 每次渲染创建独立临时目录写入 `scene.py`，拉起一次性容器强制挂载 `--network=none`、`--cpus`、`--memory`/`--memory-swap`、`--pids-limit`、`--security-opt no-new-privileges` 与 `managed-by=agent-manim` 标签。
  - 实现并发安全有界尾部日志缓冲 `tailBuffer`（256 KiB），防死循环 `print` 打爆 Go 内存同时保留末尾 Traceback。
  - 监听 `<-runCtx.Done()`（超时或上游取消）立即通过独立超时的 `docker rm -f <containerName>` 同步强杀并销毁容器，配合 `defer` 兜底与 `CleanupOrphans`，杜绝孤儿容器与 `/tmp` 残留。
- 补齐 `internal/sandbox/parser_test.go` 与 `internal/sandbox/runner_test.go`（覆盖纯单测、伪子进程强杀/取消/报错/孤儿清理单测，以及真实 Docker 集成测试 `TestDocker*`）。

### 踩坑与验证说明
1. **超时强杀不能仅靠 `exec.CommandContext`**
   - **原因**：`exec.CommandContext` 超时只会杀掉本地 `docker` CLI 客户端进程，Docker Daemon 里的 Manim 容器仍会在后台空转变成孤儿容器。
   - **解决**：单独监听 `<-runCtx.Done()` 后，用独立 `context.Background()`（10s 超时）同步执行 `docker rm -f <containerName>`，再回收 `cmd.Wait()` 协程，兼顾零孤儿容器与零 Goroutine 泄漏。
2. **本地验证状态**
   - `go vet ./...` 与 `go test -v -count=1 ./...` 全部单元/伪进程测试通过。
   - 本机当前 `CGO_ENABLED=0`（未安装 gcc），`-race` 检测需在配置 MinGW/gcc 或 Linux/CI 环境执行；Docker Desktop 当前未启动，3 个 `TestDocker*` 真实容器集成测试自动跳过，启动 Docker Desktop 后运行 `go test -v -count=1 -run TestDocker ./internal/sandbox/...` 即可完成真机实测。

---

## 2026-12-22 · S3：L2 几何布局探针、双引擎模型底座与核心 Agent 骨架

### 完成项
- **配置开关补齐**：`internal/config` 与 `.env.example` 新增 `EnableDeterministicAudit`（默认 `true`）与 `EnableTTS`（默认 `false`），并将默认模型示例切换为 DeepSeek（`https://api.deepseek.com/v1` / `deepseek-chat`）。
- **L2 确定性几何探针**：
  - 编写 `docker/manim-sandbox/manim_probe.py`（通过 `//go:embed` 同步内嵌进 `internal/sandbox/manim_probe.py`，现有 `agent-manim-sandbox:v1` 镜像免重建即用），在 `-ql` 渲染时包装 `Scene.play` / `Scene.wait` / `Scene.tear_down` 采样活跃 `Mobject` 包围盒并产出 `layout_report.json`，将 `Text`/`MathTex`/`Tex`/`Title` 视为原子单元防止字形内部误报重叠。
  - 实现 `internal/sandbox/layout.go` 并在 `Runner.Render` 中接入 `EnableLayoutProbe`，0 Token 拦截安全区越界（`X:[-6.8,6.8], Y:[-3.7,3.7]`）、文本/公式重叠与空屏。
- **双引擎模型客户端**：
  - `internal/agent/client.go`：纯标准库 `net/http` OpenAI 兼容客户端，管理 `TierStrong`/`TierLight` 端点、超时、`429/5xx` 指数退避重试、`UsageHook` 埋点回调，并原生兼容 DeepSeek `deepseek-reasoner`（自动省略 `temperature`/`response_format` 并保留 `reasoning_content`）。
  - `internal/agent/decision/jev.go`：实现 Jev（System 1）`Choice`/`Score`/`Boolean`/`Box` 原语，未配置、关闭开关、超时或上游异常时自动返回调用方指定的安全降级值。
- **核心 Agent 骨架**：
  - `internal/agent/planner.go`（结构化 `SceneSpec` 分镜 + 真值轨迹 + 检索词 + Markdown JSON 围栏提取与归一化）、`coder.go`（ManimCE v0.22 规范 Prompt + 记忆注入 + 代码围栏提取）、`repair.go`（无状态 `O(1)` 上下文局部修复，统一消费编译报错 / L2 几何 / L2 媒体 / L4 VLM 反馈）。

### 验证状态
- `python -m py_compile docker/manim-sandbox/manim_probe.py` 通过。
- `go vet ./...` 与 `go test -v -count=1 ./...` 全部 4 个包（`internal/config`、`internal/sandbox`、`internal/agent`、`internal/agent/decision`）单元测试与伪进程测试全绿；`TestDocker*`（含新增的 `TestDockerRenderLayoutProbeDetectsOOBAndOverlap`）待本机开启 Docker Desktop 后真机补测。

### 踩坑记录（Windows `cmd.exe` 启动配置报错）
1. **在 `cmd.exe` 运行 `go run ./cmd/server` 报 `env: no parser found for field "Server" of type "config.ServerConfig"`**
   - **现象**：PowerShell 下单测全绿，但换到 Windows `cmd.exe` 执行 `go run ./cmd/server` 时，`caarlos0/env/v11` 对全部 12 个嵌套结构体字段报 `no parser found`。
   - **根因**：`cmd.exe` 会向进程注入隐藏盘符目录环境变量（如 `=E:=E:\project\agent-manim`）；原代码用 `strings.Cut(kv, "=")` 拆出空键 `""` 写入 `merged[""]`，导致 `caarlos0/env` 认为无 tag 嵌套结构体命中了键 `""` 并尝试按标量解析。
   - **解决**：在 `internal/config/config.go` 中合并环境变量时严格过滤 `k != ""`，并补充 `TestMergeEnvironIgnoresWindowsCmdDriveVars` 回归单测。
2. **Windows Docker Desktop 挂载卷偶发 `ParseError: no element found: line 1, column 0`**
   - **现象**：Manim 渲染到中途调用 `Text(...)` / `MathTex(...)` 时，偶发在 `svg_mobject.py:200 (ET.parse(file_path))` 抛出 `ParseError: no element found: line 1, column 0`，但事后在宿主机检查 `.svg` 文件内容却是完整的。
   - **根因**：容器直接把 Manim `media/` 中间产物写入 Windows 宿主机 bind mount（`/manim/media`），在 Docker Desktop VirtioFS 跨系统文件缓存下，Cairo 写完 `.svg` 后 Python 微秒级立刻 `ET.parse` 偶尔读到未刷新的 0 字节文件。
   - **解决**：在 `internal/sandbox/runner.go` 与 `manim_probe.py` 中统一改为 `--media_dir /tmp/manim_media` 与 `-e XDG_CACHE_HOME=/tmp/.cache`（全部中间文件落容器内原生 Linux 文件系统），渲染成功后再将成品 `.mp4` 导出至 `/manim/media/videos/`。5 轮连测 5/5 通过且 I/O 显著提速。
