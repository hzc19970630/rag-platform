-- Zero-overhead enforce RLS triggers (M14-B4).
--
-- In TENANT_RLS_MODE=enforce, PostgreSQL's tenant_isolation row-level security
-- policies already enforce tenant isolation natively on every statement. Leaving
-- the M13 shadow-mode AFTER INSERT OR UPDATE OR DELETE FOR EACH ROW PL/pgSQL
-- trigger (rls_shadow_write) enabled adds avoidable per-row trigger overhead on
-- every write across all 76 RLS-protected tables.
--
-- This migration disables rls_shadow_write on every public table that currently
-- carries the strict tenant_isolation policy while keeping the trigger
-- definitions intact in pg_trigger so scripts/m13_rls_mode.sh can re-enable
-- them cleanly if an operator switches back to shadow mode.
DO $$
DECLARE
    rec RECORD;
BEGIN
    FOR rec IN
        SELECT n.nspname, c.relname
        FROM pg_trigger t
        JOIN pg_class c ON c.oid = t.tgrelid
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public'
          AND t.tgname = 'rls_shadow_write'
          AND NOT t.tgisinternal
          AND EXISTS (
              SELECT 1
              FROM pg_policies p
              WHERE p.schemaname = n.nspname
                AND p.tablename = c.relname
                AND p.policyname = 'tenant_isolation'
          )
        ORDER BY c.relname
    LOOP
        EXECUTE format('ALTER TABLE %I.%I DISABLE TRIGGER rls_shadow_write', rec.nspname, rec.relname);
    END LOOP;
END
$$;
