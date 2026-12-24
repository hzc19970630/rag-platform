-- Store per-tenant document vision/OCR model selection in PostgreSQL so admins
-- pick any catalog model with supports_vision=true directly in the workbench UI
-- ("组织管理 -> 模型服务"), keeping .env OCR_VISION_MODEL as the optional deployment default.
-- Empty = inherit deployment default; '__disabled__' = disabled for this tenant.

ALTER TABLE tenants
    ADD COLUMN IF NOT EXISTS ocr_vision_model VARCHAR(128) NOT NULL DEFAULT '';

COMMENT ON COLUMN tenants.ocr_vision_model IS
    'Tenant document vision model override: empty inherits OCR_VISION_MODEL, __disabled__ disables OCR, otherwise names a catalog chat model with supports_vision=true.';
