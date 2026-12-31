-- Removes the Kubernetes metadata projection columns added by
-- 002_record_k8s_metadata.up.sql.
--
-- Precondition: no running application may depend on these columns. This is
-- not an automatic rollback step for a release. Rolling an application back
-- runs the previous release against the newer schema, which these nullable
-- columns do not disturb, and migrate-to refuses a target below the current
-- version. The file exists because published migrations can never be fixed
-- later, so every down file is written and proven by
-- TestDownMigrationsReverseUp before it ships, in case the downgrade policy
-- changes. Dropping the columns discards any projected values with them.
--
-- Idempotent and with the same lock policy as the up migration. See
-- README.md, "Adding a migration".
SET LOCAL lock_timeout = '30s';

ALTER TABLE records DROP COLUMN IF EXISTS api_group;
ALTER TABLE records DROP COLUMN IF EXISTS api_version;
ALTER TABLE records DROP COLUMN IF EXISTS kind;
ALTER TABLE records DROP COLUMN IF EXISTS namespace;
ALTER TABLE records DROP COLUMN IF EXISTS object_name;
ALTER TABLE records DROP COLUMN IF EXISTS object_uid;
ALTER TABLE records DROP COLUMN IF EXISTS cluster_created_time;
ALTER TABLE records DROP COLUMN IF EXISTS cluster_updated_time;
ALTER TABLE records DROP COLUMN IF EXISTS cluster_deleted_time;
ALTER TABLE records DROP COLUMN IF EXISTS owner_uids;
