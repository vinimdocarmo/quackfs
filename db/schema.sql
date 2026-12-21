CREATE EXTENSION IF NOT EXISTS btree_gist;

-- Create files table
CREATE TABLE IF NOT EXISTS files (
    id BIGSERIAL PRIMARY KEY,
    name TEXT UNIQUE NOT NULL
);

-- Create versions table
CREATE TABLE IF NOT EXISTS versions (
    id BIGSERIAL PRIMARY KEY,
    tag TEXT NOT NULL,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

-- Create snapshot_layers table
CREATE TABLE IF NOT EXISTS snapshot_layers (
    id BIGSERIAL PRIMARY KEY,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    version_id BIGINT NOT NULL UNIQUE REFERENCES versions(id),
    object_key VARCHAR(255) NOT NULL
);

CREATE TABLE IF NOT EXISTS checkpoint_upload_reservations (
    upload_id UUID PRIMARY KEY,
    file_id BIGINT NOT NULL REFERENCES files(id),
    request_key TEXT NOT NULL,
    candidate_sha256 BYTEA NOT NULL CHECK (octet_length(candidate_sha256) = 32),
    UNIQUE (file_id, request_key, candidate_sha256)
);

-- Create file_snapshot_layers join table
CREATE TABLE IF NOT EXISTS file_snapshot_layers (
    file_id BIGINT NOT NULL REFERENCES files(id),
    snapshot_layer_id BIGINT NOT NULL REFERENCES snapshot_layers(id),
    PRIMARY KEY (file_id, snapshot_layer_id)
);

-- Create chunks table with proper index creation and range columns
CREATE TABLE IF NOT EXISTS chunks (
    id BIGSERIAL PRIMARY KEY,
    snapshot_layer_id BIGINT NOT NULL REFERENCES snapshot_layers(id),
    layer_range INT8RANGE NOT NULL,
    file_range INT8RANGE NOT NULL,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    -- for any given snapshot_layer_id, there should be no overlapping layer_ranges
    EXCLUDE USING GIST (snapshot_layer_id WITH =, layer_range WITH &&)
);

-- Create heads table to track which version a file is currently pointing to
CREATE TABLE IF NOT EXISTS heads (
    id BIGSERIAL PRIMARY KEY,
    file_id BIGINT NOT NULL REFERENCES files(id),
    version_id BIGINT NOT NULL REFERENCES versions(id),
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (file_id)
);

CREATE INDEX IF NOT EXISTS idx_files_name ON files(name);
CREATE INDEX IF NOT EXISTS idx_versions_tag ON versions(tag);
CREATE INDEX IF NOT EXISTS idx_file_snapshot_layers_snapshot_layer_id ON file_snapshot_layers(snapshot_layer_id);
CREATE INDEX IF NOT EXISTS idx_chunks_layer_range ON chunks USING GIST(snapshot_layer_id, file_range);
