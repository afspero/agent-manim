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
