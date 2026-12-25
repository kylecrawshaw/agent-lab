-- Step 3: vendor connections (PR 3a) and the MCP gateway's bookkeeping (PR 3b).
-- Encrypted columns hold nonce || AES-256-GCM ciphertext under VAULT_KEY with
-- additional data table/column/primary-key. No column holds a plaintext token.
CREATE TABLE oauth_clients (
  vendor TEXT PRIMARY KEY, client_id TEXT NOT NULL,
  client_secret_enc BLOB, registration_json TEXT, created_at TIMESTAMP NOT NULL
);
CREATE TABLE vendor_tokens (
  subject TEXT NOT NULL REFERENCES users(subject),
  vendor  TEXT NOT NULL,
  access_token_enc BLOB NOT NULL, refresh_token_enc BLOB,
  scopes TEXT NOT NULL, expires_at TIMESTAMP,
  connected_at TIMESTAMP NOT NULL, updated_at TIMESTAMP NOT NULL,
  PRIMARY KEY (subject, vendor)
);
CREATE TABLE missing (
  subject TEXT NOT NULL, vendor TEXT NOT NULL,
  seen_at TIMESTAMP NOT NULL, claimed_at TIMESTAMP,
  PRIMARY KEY (subject, vendor, seen_at)
);
CREATE TABLE catalogs (
  vendor TEXT PRIMARY KEY, tools_json TEXT NOT NULL, fetched_at TIMESTAMP NOT NULL
);
