DROP TABLE IF EXISTS model_usage_events;
DROP TABLE IF EXISTS model_budget_policies;

ALTER TABLE knowledge_bases
    DROP COLUMN IF EXISTS ocr_fallback_models,
    DROP COLUMN IF EXISTS chat_fallback_models;

ALTER TABLE model_catalog_entries
    DROP COLUMN IF EXISTS output_cost_per_million_usd,
    DROP COLUMN IF EXISTS input_cost_per_million_usd;
