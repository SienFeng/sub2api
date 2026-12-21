-- 用户输入记录按「用户 → 对话 → 聊天记录」展示。只加列，不动原唯一约束：对话与轮次已并入 content_hash 的计算，
-- 新旧版本可同时写入。旧行不回填，session_id 为空即「未区分对话」，到期自动删除。
ALTER TABLE user_prompt_records
    ADD COLUMN IF NOT EXISTS session_id VARCHAR(255) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS source VARCHAR(16) NOT NULL DEFAULT 'user',
    ADD COLUMN IF NOT EXISTS client_context BYTEA;

COMMENT ON COLUMN user_prompt_records.session_id IS '客户端自报的会话 ID；必须与 user_id 一起使用，空表示未区分对话。';
COMMENT ON COLUMN user_prompt_records.source IS 'user 用户 / subagent 子代理任务 / auxiliary 客户端后台请求（自动审批、标题、压缩、记忆等）。';
COMMENT ON COLUMN user_prompt_records.client_context IS '客户端自动附带的内容（gzip），与用户说的话分开保存。';

CREATE INDEX IF NOT EXISTS idx_user_prompt_records_conversation
    ON user_prompt_records(user_id, session_id, created_at DESC, id DESC);
