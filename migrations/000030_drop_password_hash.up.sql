-- SMA-176 (agent standard): people sign in only through Zer0, so users have no
-- password. Drop the unused column (Zer0 sign-in stored a "!zer0-sign-in" sentinel).
ALTER TABLE users DROP COLUMN IF EXISTS password_hash;
