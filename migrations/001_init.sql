-- =============================================================================
-- agent-manim 极简初始化建表脚本（001_init.sql）
-- 字段 100% 对齐 PROJECT_PLAN.md，4 张核心表，全脚本幂等可重复执行
-- =============================================================================

BEGIN;

-- 仅启用必需的 pgvector 扩展（PG16 已原生内置 gen_random_uuid()）
CREATE EXTENSION IF NOT EXISTS vector;

-- -----------------------------------------------------------------------------
-- 1. video_tasks：主任务表（顶层状态机 + Token 累计）
-- 状态流转：PENDING -> PLANNING -> RENDERING_QL -> RENDERING_QH -> MERGING -> DONE / FAILED / CANCELED
-- 乐观锁：更新状态时用前置状态条件（WHERE id = $1 AND status = $2），不额外维护 version 列
-- -----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS video_tasks (
    id           UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id      VARCHAR(64)  NOT NULL,
    topic        TEXT         NOT NULL,
    status       VARCHAR(32)  NOT NULL DEFAULT 'PENDING',
    total_tokens INT          NOT NULL DEFAULT 0,
    video_url    TEXT         NOT NULL DEFAULT '',
    error_msg    TEXT         NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

-- -----------------------------------------------------------------------------
-- 2. scene_jobs：分镜任务表（短期工作记忆 + 断点续传 + 归因钩子）
-- -----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS scene_jobs (
    id                  BIGSERIAL    PRIMARY KEY,
    task_id             UUID         NOT NULL REFERENCES video_tasks(id) ON DELETE CASCADE,
    scene_idx           INT          NOT NULL,
    script              TEXT         NOT NULL,
    code                TEXT         NOT NULL DEFAULT '',
    status              VARCHAR(32)  NOT NULL DEFAULT 'PENDING',
    repair_rounds       INT          NOT NULL DEFAULT 0,
    vlm_passed          BOOLEAN,
    vlm_feedback        JSONB,
    preview_url         TEXT         NOT NULL DEFAULT '',
    hd_url              TEXT         NOT NULL DEFAULT '',
    -- 本次生成注入 Prompt 的长期记忆 ID 数组（逻辑关联 evolution_memories.id）
    injected_memory_ids BIGINT[]     NOT NULL DEFAULT '{}',

    UNIQUE (task_id, scene_idx)
);

-- -----------------------------------------------------------------------------
-- 3. evolution_memories：长期进化记忆表（pgvector 向量 + tsvector 全文 + 淘汰）
-- mem_type 取值：'ANTI_PATTERN'（避坑） / 'SKILL'（模板） / 'API_DOC'（文档）
-- -----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS evolution_memories (
    id            BIGSERIAL        PRIMARY KEY,
    mem_type      VARCHAR(32)      NOT NULL,
    title         VARCHAR(255)     NOT NULL,
    content       TEXT             NOT NULL,
    -- PG 自动生成列：写入/更新时自动维护全文分词，供 GIN 索引做精确 API 召回
    content_tsv   TSVECTOR         GENERATED ALWAYS AS (
                      to_tsvector('simple', coalesce(title, '') || ' ' || coalesce(content, ''))
                  ) STORED,
    -- 语义向量（1536 维），允许冷启动初始为 NULL，后续批量补全
    embedding     VECTOR(1536),
    hit_count     INT              NOT NULL DEFAULT 0,
    success_count INT              NOT NULL DEFAULT 0,
    -- 拉普拉斯平滑分：(success_count + 1.0) / (hit_count + 2.0)
    score         DOUBLE PRECISION NOT NULL DEFAULT 0.5,
    is_active     BOOLEAN          NOT NULL DEFAULT TRUE,
    created_at    TIMESTAMPTZ      NOT NULL DEFAULT NOW(),

    UNIQUE (mem_type, title)
);

-- 混合检索核心索引：第 1 路 HNSW 语义向量 + 第 2 路 GIN 全文倒排
CREATE INDEX IF NOT EXISTS idx_evolution_memories_embedding_hnsw
    ON evolution_memories USING hnsw (embedding vector_cosine_ops);

CREATE INDEX IF NOT EXISTS idx_evolution_memories_content_tsv_gin
    ON evolution_memories USING gin (content_tsv);

-- -----------------------------------------------------------------------------
-- 4. trace_logs：全链路调用追踪表（成本核算 + 5 组消融评测报表）
-- -----------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS trace_logs (
    id                BIGSERIAL    PRIMARY KEY,
    task_id           UUID         NOT NULL REFERENCES video_tasks(id) ON DELETE CASCADE,
    scene_idx         INT,
    agent_role        VARCHAR(32)  NOT NULL,
    model_name        VARCHAR(128) NOT NULL,
    prompt_tokens     INT          NOT NULL DEFAULT 0,
    completion_tokens INT          NOT NULL DEFAULT 0,
    latency_ms        INT          NOT NULL DEFAULT 0,
    success           BOOLEAN      NOT NULL DEFAULT TRUE,
    created_at        TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

COMMIT;
