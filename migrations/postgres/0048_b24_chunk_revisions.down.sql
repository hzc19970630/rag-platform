DROP TABLE IF EXISTS chunk_revisions;
ALTER TABLE message_citations DROP COLUMN IF EXISTS chunk_revision;
ALTER TABLE chunks DROP COLUMN IF EXISTS current_revision;
