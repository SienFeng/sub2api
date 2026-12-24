-- Per-group long-context billing for OpenAI models. Both only apply while
-- long_context_pricing_enabled is on.
--   openai_sub_long_context_pricing  charge the official long-context tier for
--                                    GPT-6.1 / 6.2 / 6.3 requests served by
--                                    ChatGPT-subscription (OAuth) accounts,
--                                    which are otherwise exempt
--   openai_long_context_threshold    total input tokens above which the tier
--                                    applies; 0 follows the official catalog
-- Existing groups keep the previous behaviour.
ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS openai_sub_long_context_pricing BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS openai_long_context_threshold INTEGER NOT NULL DEFAULT 0;
