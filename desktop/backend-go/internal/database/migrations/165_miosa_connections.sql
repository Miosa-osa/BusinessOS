-- A person's MIOSA connection (MIO-1105): the workspace they signed in to with their MIOSA
-- account, and the short-lived, refreshing key MIOSA issued this install for it. The tokens are
-- stored encrypted (internal/security TokenEncryption), never in the clear.
CREATE TABLE IF NOT EXISTS miosa_connections (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES "user"(id) ON DELETE CASCADE,
    miosa_user_id TEXT NOT NULL,
    install_id TEXT NOT NULL,
    organization_id TEXT NOT NULL,
    organization_name TEXT,
    organization_slug TEXT,
    workspace_id TEXT NOT NULL,
    workspace_name TEXT,
    workspace_slug TEXT,
    engine JSONB,
    access_token_enc TEXT NOT NULL,
    access_expires_at TIMESTAMPTZ,
    refresh_token_enc TEXT NOT NULL,
    refresh_expires_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_miosa_connections_user_workspace
    ON miosa_connections (user_id, workspace_id);
