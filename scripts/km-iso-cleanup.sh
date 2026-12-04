#!/usr/bin/env bash
# Removes users, tenants and related rows created by the isolation tests
# (users named kmiso_*) from a development database. Refuses to run if a test
# tenant contains any user that is not a kmiso_ user.
#
# Usage: scripts/km-iso-cleanup.sh            # container WeKnora-postgres-dev
#        USER_PREFIX=other_ scripts/km-iso-cleanup.sh   # default prefix: kmiso_
#        PG_CONTAINER=name PG_USER=u PG_DB=d scripts/km-iso-cleanup.sh
set -euo pipefail

C="${PG_CONTAINER:-WeKnora-postgres-dev}"
U="${PG_USER:-postgres}"
D="${PG_DB:-WeKnora}"

P="${USER_PREFIX:-kmiso_}"

docker exec -i "$C" psql -U "$U" -d "$D" -v ON_ERROR_STOP=1 -v "prefix=^$P" <<'EOF'
BEGIN;
CREATE TEMP TABLE _u AS SELECT id, tenant_id FROM users WHERE username ~ :'prefix';
CREATE TEMP TABLE _t AS SELECT DISTINCT tenant_id AS id FROM _u WHERE tenant_id <> 0;
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM users WHERE tenant_id IN (SELECT id FROM _t) AND id NOT IN (SELECT id FROM _u)) THEN
    RAISE EXCEPTION 'foreign users in test tenants';
  END IF;
  IF EXISTS (SELECT 1 FROM tenant_members WHERE tenant_id IN (SELECT id FROM _t) AND user_id NOT IN (SELECT id FROM _u)) THEN
    RAISE EXCEPTION 'foreign members in test tenants';
  END IF;
END $$;
CREATE TEMP TABLE _o AS SELECT id FROM organizations WHERE owner_id IN (SELECT id FROM _u);
CREATE TEMP TABLE _kb AS SELECT id FROM knowledge_bases WHERE tenant_id IN (SELECT id FROM _t);
CREATE TEMP TABLE _s AS SELECT id FROM sessions WHERE tenant_id IN (SELECT id FROM _t);
DELETE FROM embeddings WHERE knowledge_base_id IN (SELECT id FROM _kb);
DELETE FROM knowledge_processing_spans WHERE knowledge_id IN (SELECT id FROM knowledges WHERE tenant_id IN (SELECT id FROM _t));
DELETE FROM knowledge_tag_relations WHERE knowledge_id IN (SELECT id FROM knowledges WHERE tenant_id IN (SELECT id FROM _t));
DELETE FROM message_artifacts WHERE session_id IN (SELECT id FROM _s);
DELETE FROM session_sandbox_assignments WHERE session_id IN (SELECT id FROM _s);
DELETE FROM messages WHERE session_id IN (SELECT id FROM _s);
DELETE FROM im_channel_sessions WHERE session_id IN (SELECT id FROM _s);
DELETE FROM kb_shares WHERE knowledge_base_id IN (SELECT id FROM _kb) OR organization_id IN (SELECT id FROM _o) OR source_tenant_id IN (SELECT id FROM _t);
DELETE FROM agent_shares WHERE organization_id IN (SELECT id FROM _o) OR source_tenant_id IN (SELECT id FROM _t);
DELETE FROM organization_join_requests WHERE organization_id IN (SELECT id FROM _o) OR user_id IN (SELECT id FROM _u);
DELETE FROM organization_members_pre_plan3 WHERE organization_id IN (SELECT id FROM _o) OR user_id IN (SELECT id FROM _u);
DELETE FROM organization_tenant_members WHERE organization_id IN (SELECT id FROM _o) OR tenant_id IN (SELECT id FROM _t);
DELETE FROM organizations WHERE id IN (SELECT id FROM _o);
DELETE FROM auth_tokens WHERE user_id IN (SELECT id FROM _u);
DO $$ DECLARE r record; n bigint; BEGIN
  FOR r IN SELECT DISTINCT table_name FROM information_schema.columns
           WHERE table_schema='public' AND column_name='tenant_id' AND table_name NOT IN ('users','tenants') LOOP
    EXECUTE format('DELETE FROM %I WHERE tenant_id IN (SELECT id FROM _t)', r.table_name);
    GET DIAGNOSTICS n = ROW_COUNT;
    IF n > 0 THEN RAISE NOTICE '% -> %', r.table_name, n; END IF;
  END LOOP;
END $$;
DELETE FROM users WHERE id IN (SELECT id FROM _u);
DELETE FROM tenants WHERE id IN (SELECT id FROM _t);
SELECT 'remaining users', count(*) FROM users WHERE username ~ :'prefix';
COMMIT;
EOF

# Manual-knowledge files are stored per tenant; the tenant ids are gone from the
# database now, so leftovers are only removed when the caller names them.
echo "done. Remove .local-data/files/<tenant_id> for the deleted tenants if needed."
