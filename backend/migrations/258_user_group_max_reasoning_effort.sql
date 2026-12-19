-- 用户专属分组推理上限：同一分组里给个别用户设更低的推理强度上限。
--   max_reasoning_effort NULL     → 该用户沿用分组的 max_reasoning_effort
--   max_reasoning_effort 非 NULL  → 该用户在此分组的上限（minimal/low/medium/high/xhigh/max，
--                                   按分组平台校验），只比分组上限更严；请求高于它时改成它后转发，
--                                   不拒绝请求（分组设成超限拒绝时，对该用户也改为降档）
ALTER TABLE user_group_rate_multipliers
    ADD COLUMN IF NOT EXISTS max_reasoning_effort VARCHAR(20) NULL;

COMMENT ON COLUMN user_group_rate_multipliers.max_reasoning_effort IS '专属推理强度上限；NULL 表示沿用分组上限；高于上限的请求降到上限后转发。';
