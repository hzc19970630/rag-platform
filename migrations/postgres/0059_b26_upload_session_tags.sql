-- B26: persist optional validated tag IDs on resumable upload sessions so tags
-- (such as "faq") are attached atomically in the registration transaction
-- before the ingestion pipeline begins chunking.
ALTER TABLE upload_sessions
    ADD COLUMN IF NOT EXISTS tag_ids JSONB NOT NULL DEFAULT '[]'::jsonb;
