-- Rollback for 0065_disable_enforce_rls_shadow_triggers.sql:
-- Re-enable the rls_shadow_write audit trigger on every public table that
-- defines it (tgenabled = 'O').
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
        ORDER BY c.relname
    LOOP
        EXECUTE format('ALTER TABLE %I.%I ENABLE TRIGGER rls_shadow_write', rec.nspname, rec.relname);
    END LOOP;
END
$$;
