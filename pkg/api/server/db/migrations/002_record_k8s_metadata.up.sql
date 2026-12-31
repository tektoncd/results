-- Kubernetes metadata projection columns on records.
--
-- Each column holds one field of the Kubernetes object that records.data
-- already carries, so that queries and later indexes do not have to parse the
-- JSON document. records.data stays the source of truth: these columns are
-- derived from it and never the other way round.
--
-- Nothing reads or writes them in this release. SRVKP-13138 adds the writer
-- that fills them in for new records and the backfill for existing ones.
-- Every column is therefore nullable with no default, existing rows keep
-- NULL, and RequiredSchemaVersion is not raised: no code in this release
-- depends on them, and an API server or retention policy agent of an earlier
-- release keeps writing and deleting records unchanged.
--
-- The file sets its own lock_timeout, like every migration that is not a lone
-- concurrent index build: these ALTER TABLE statements take ACCESS EXCLUSIVE
-- on records and must give up quickly rather than queue application queries
-- behind themselves. SET LOCAL applies to the rest of this file and ends with
-- it. See README.md, "Each file states how long it may block".
SET LOCAL lock_timeout = '30s';

ALTER TABLE records ADD COLUMN IF NOT EXISTS api_group text;
ALTER TABLE records ADD COLUMN IF NOT EXISTS api_version text;
ALTER TABLE records ADD COLUMN IF NOT EXISTS kind text;
ALTER TABLE records ADD COLUMN IF NOT EXISTS namespace text;
ALTER TABLE records ADD COLUMN IF NOT EXISTS object_name text;
ALTER TABLE records ADD COLUMN IF NOT EXISTS object_uid text;
ALTER TABLE records ADD COLUMN IF NOT EXISTS cluster_created_time timestamptz;
ALTER TABLE records ADD COLUMN IF NOT EXISTS cluster_updated_time timestamptz;
ALTER TABLE records ADD COLUMN IF NOT EXISTS cluster_deleted_time timestamptz;
ALTER TABLE records ADD COLUMN IF NOT EXISTS owner_uids text[];

COMMENT ON COLUMN records.api_group IS 'Kubernetes API group of the object in records.data. Empty string for the core group. In this and every other Kubernetes metadata column of this table, NULL means the record is not an eligible Kubernetes object or has not been projected yet.';
COMMENT ON COLUMN records.api_version IS 'Version segment only, such as v1 or v1beta1, without the group.';
COMMENT ON COLUMN records.kind IS 'Object kind.';
COMMENT ON COLUMN records.namespace IS 'Object namespace. Empty string for cluster-scoped objects.';
COMMENT ON COLUMN records.object_name IS 'metadata.name of the object.';
COMMENT ON COLUMN records.object_uid IS 'metadata.uid of the object.';
COMMENT ON COLUMN records.cluster_created_time IS 'metadata.creationTimestamp of the object.';
COMMENT ON COLUMN records.cluster_updated_time IS 'Cluster-side last modification, the greatest metadata.managedFields entry time. Not a copy of records.updated_time, which tracks the Results row. NULL when unknown.';
COMMENT ON COLUMN records.cluster_deleted_time IS 'metadata.deletionTimestamp of the object. NULL when the object is not deleted.';
COMMENT ON COLUMN records.owner_uids IS 'The uid of every metadata.ownerReferences entry. Empty array when the object has no owners.';
