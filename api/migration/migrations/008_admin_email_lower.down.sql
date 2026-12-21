DROP INDEX IF EXISTS admin_members_email_lower_unique;
ALTER TABLE admin_members DROP CONSTRAINT IF EXISTS admin_members_email_normalized;
ALTER TABLE admin_members ADD CONSTRAINT admin_members_email_key UNIQUE(email);
ALTER TABLE admin_members
    DROP COLUMN setup_token_expires_at,
    DROP COLUMN setup_token_hash;
