-- 0001_init: people bound to Slack, single-use link states, and an audit log.
-- Times are UTC text in one fixed-width format (see store.go), so they
-- compare correctly as strings.
CREATE TABLE users (
  subject            TEXT PRIMARY KEY,            -- Keycloak sub
  issuer             TEXT NOT NULL,
  email              TEXT NOT NULL,
  slack_team         TEXT NOT NULL,
  slack_user         TEXT NOT NULL,
  refresh_token_enc  BLOB,                        -- NULL when signed out or expired
  refresh_expires_at TIMESTAMP,
  signed_in_at       TIMESTAMP NOT NULL,
  updated_at         TIMESTAMP NOT NULL,
  UNIQUE (slack_team, slack_user)
);
CREATE TABLE states (
  id            TEXT PRIMARY KEY,                 -- random 128-bit, also inside the signed state
  kind          TEXT NOT NULL CHECK (kind IN ('signin','connect')),
  slack_team    TEXT NOT NULL,
  slack_user    TEXT NOT NULL,
  slack_email   TEXT,                             -- signin only
  subject       TEXT,                             -- connect only
  vendor        TEXT,                             -- connect only
  ref           TEXT,                             -- the bot's opaque reference
  pkce_verifier TEXT NOT NULL,
  nonce         TEXT,
  expires_at    TIMESTAMP NOT NULL,               -- created + 10 minutes
  used_at       TIMESTAMP
);
CREATE TABLE audit (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  at TIMESTAMP NOT NULL, subject TEXT, slack_user TEXT,
  action TEXT NOT NULL,                           -- signin, signin_refused, refresh_failed, signout, connect, disconnect, vendor_401, mcp_call
  vendor TEXT, detail TEXT                        -- never a token
);
