-- Session identifiers are now 64-character SHA-256 digests of the cookie token.
-- Rows written by older versions hold the raw token: they can never match a
-- digest, and keeping them would leave a plaintext credential in the database
-- (and in every copy of it). Drop only those rows so a rerun stays idempotent.
DELETE FROM sessions WHERE length(id) <> 64 OR id GLOB '*[^0-9a-f]*';
