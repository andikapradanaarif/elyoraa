ALTER TABLE admin_members
    ADD COLUMN setup_token_hash TEXT,
    ADD COLUMN setup_token_expires_at TIMESTAMPTZ;

-- Fold mixed-case duplicates into the oldest row before enforcing a
-- case-insensitive email identity. Sessions are moved to the surviving row;
-- admin role, an existing PIN, and invite provenance are preserved when the
-- surviving row does not already have them.
CREATE TEMP TABLE admin_member_email_map AS
SELECT
    id,
    lower(trim(email)) AS normalized_email,
    min(id) OVER (PARTITION BY lower(trim(email))) AS canonical_id
FROM admin_members;

UPDATE admin_members AS canonical
SET
    pin_hash = COALESCE(canonical.pin_hash, merged.pin_hash),
    invited_by = COALESCE(NULLIF(canonical.invited_by, ''), merged.invited_by),
    role = CASE WHEN canonical.role = 'admin' OR merged.has_admin THEN 'admin' ELSE canonical.role END
FROM (
    SELECT
        map.normalized_email,
        bool_or(m.role = 'admin') AS has_admin,
        (array_agg(m.pin_hash ORDER BY m.id) FILTER (WHERE m.pin_hash IS NOT NULL))[1] AS pin_hash,
        (array_agg(m.invited_by ORDER BY m.id) FILTER (WHERE NULLIF(m.invited_by, '') IS NOT NULL))[1] AS invited_by
    FROM admin_member_email_map AS map
    JOIN admin_members AS m ON m.id = map.id
    GROUP BY map.normalized_email
) AS merged
JOIN admin_member_email_map AS cmap
    ON cmap.normalized_email = merged.normalized_email
   AND cmap.id = cmap.canonical_id
WHERE canonical.id = cmap.id;

UPDATE admin_sessions AS s
SET member_id = map.canonical_id
FROM admin_member_email_map AS map
WHERE s.member_id = map.id
  AND map.id <> map.canonical_id;

DELETE FROM admin_members AS m
USING admin_member_email_map AS map
WHERE m.id = map.id
  AND map.id <> map.canonical_id;

DROP TABLE admin_member_email_map;

UPDATE admin_members SET email = lower(trim(email));

ALTER TABLE admin_members DROP CONSTRAINT IF EXISTS admin_members_email_key;
ALTER TABLE admin_members
    ADD CONSTRAINT admin_members_email_normalized CHECK (email = lower(trim(email)));
CREATE UNIQUE INDEX admin_members_email_lower_unique ON admin_members (lower(email));
