-- 用户输入记录：每个用户每天按内容去重，正文 gzip 压缩，到期由后台任务删除。
CREATE TABLE IF NOT EXISTS user_prompt_records (
    id            BIGSERIAL PRIMARY KEY,
    user_id       BIGINT NOT NULL,
    user_email    VARCHAR(255) NOT NULL DEFAULT '',
    api_key_id    BIGINT NOT NULL DEFAULT 0,
    api_key_name  VARCHAR(100) NOT NULL DEFAULT '',
    group_name    VARCHAR(255) NOT NULL DEFAULT '',
    endpoint      TEXT NOT NULL DEFAULT '',
    provider      VARCHAR(64) NOT NULL DEFAULT '',
    model         TEXT NOT NULL DEFAULT '',
    request_id    TEXT NOT NULL DEFAULT '',
    record_date   DATE NOT NULL,
    content_hash  CHAR(64) NOT NULL,
    content       BYTEA NOT NULL,
    content_bytes INT NOT NULL DEFAULT 0,
    truncated     BOOLEAN NOT NULL DEFAULT FALSE,
    preview       TEXT NOT NULL DEFAULT '',
    hit_count     INT NOT NULL DEFAULT 1,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (user_id, record_date, content_hash)
);

CREATE INDEX IF NOT EXISTS idx_user_prompt_records_last_seen_at ON user_prompt_records(last_seen_at DESC);
CREATE INDEX IF NOT EXISTS idx_user_prompt_records_user_last_seen_at ON user_prompt_records(user_id, last_seen_at DESC);

-- 上游 cyber_policy 命中时留存当次请求的完整提示词，随所在日志行的保留期删除。
ALTER TABLE content_moderation_logs ADD COLUMN IF NOT EXISTS prompt_evidence BYTEA;
ALTER TABLE content_moderation_logs ADD COLUMN IF NOT EXISTS prompt_evidence_truncated BOOLEAN NOT NULL DEFAULT FALSE;
