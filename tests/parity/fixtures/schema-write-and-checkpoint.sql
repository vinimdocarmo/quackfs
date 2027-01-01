CREATE EXTENSION IF NOT EXISTS btree_gist;

-- Create database_files table
CREATE TABLE IF NOT EXISTS database_files (
    id BIGSERIAL PRIMARY KEY,
    name TEXT UNIQUE NOT NULL
);

-- Create version_tags table
CREATE TABLE IF NOT EXISTS version_tags (
    id BIGSERIAL PRIMARY KEY,
    tag TEXT NOT NULL,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

-- Create snapshot_layers table
CREATE TABLE IF NOT EXISTS snapshot_layers (
    id BIGSERIAL PRIMARY KEY,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    version_tag_id BIGINT NOT NULL UNIQUE REFERENCES version_tags(id),
    object_key VARCHAR(255) NOT NULL
);

CREATE TABLE IF NOT EXISTS reservations (
    reservation_id UUID PRIMARY KEY,
    database_file_id BIGINT NOT NULL REFERENCES database_files(id),
    request_key TEXT NOT NULL,
    candidate_sha256 BYTEA NOT NULL CHECK (octet_length(candidate_sha256) = 32),
    UNIQUE (database_file_id, request_key, candidate_sha256)
);

-- A WAL File generation already published as a Snapshot Commit, kept until
-- the WAL File is unlinked so a crash or failed unlink cannot republish it.
CREATE TABLE IF NOT EXISTS wal_generations (
    database_file_id BIGINT PRIMARY KEY REFERENCES database_files(id) ON DELETE CASCADE,
    wal_sha256 BYTEA CHECK (wal_sha256 IS NULL OR octet_length(wal_sha256) = 32),
    candidate_sha256 BYTEA NOT NULL CHECK (octet_length(candidate_sha256) = 32),
    snapshot_layer_id BIGINT NOT NULL REFERENCES snapshot_layers(id) ON DELETE CASCADE,
    version_tag_id BIGINT NOT NULL REFERENCES version_tags(id) ON DELETE CASCADE
);

-- Create layer_references join table
CREATE TABLE IF NOT EXISTS layer_references (
    database_file_id BIGINT NOT NULL REFERENCES database_files(id),
    snapshot_layer_id BIGINT NOT NULL REFERENCES snapshot_layers(id),
    PRIMARY KEY (database_file_id, snapshot_layer_id)
);

-- Create chunks table with proper index creation and range columns
CREATE TABLE IF NOT EXISTS chunks (
    id BIGSERIAL PRIMARY KEY,
    snapshot_layer_id BIGINT NOT NULL REFERENCES snapshot_layers(id),
    snapshot_layer_range INT8RANGE NOT NULL,
    database_file_range INT8RANGE NOT NULL,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    -- for any given snapshot_layer_id, there should be no overlapping snapshot_layer_ranges
    EXCLUDE USING GIST (snapshot_layer_id WITH =, snapshot_layer_range WITH &&)
);

-- Create heads table to track which Snapshot a Database File's Head pins
CREATE TABLE IF NOT EXISTS heads (
    id BIGSERIAL PRIMARY KEY,
    database_file_id BIGINT NOT NULL REFERENCES database_files(id),
    version_tag_id BIGINT NOT NULL REFERENCES version_tags(id),
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (database_file_id)
);

CREATE INDEX IF NOT EXISTS idx_database_files_name ON database_files(name);
CREATE INDEX IF NOT EXISTS idx_version_tags_tag ON version_tags(tag);
CREATE INDEX IF NOT EXISTS idx_layer_references_snapshot_layer_id ON layer_references(snapshot_layer_id);
CREATE INDEX IF NOT EXISTS idx_chunks_snapshot_layer_id_database_file_range ON chunks USING GIST(snapshot_layer_id, database_file_range);
