-- Xet read indexes (03-hf-api.md "Xet downloads"): for each LFS object large
-- enough to download through Xet, its Xet file hash. The index itself is a
-- Blob store object, xet/index/<oid>. xet_files maps the file hashes of Xet
-- uploads instead; an uploaded object can be in both tables.
CREATE TABLE xet_indexes (
    oid text PRIMARY KEY,
    xet_hash text NOT NULL,
    size bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);
--bun:split
CREATE INDEX xet_indexes_xet_hash_idx ON xet_indexes (xet_hash);
--bun:split
-- Objects the xet.index Job could not index: it tries each one again after
-- retry_after, which doubles with each failure, so a damaged object is not
-- read again every minute.
CREATE TABLE xet_index_failures (
    oid text PRIMARY KEY,
    failures integer NOT NULL,
    last_error text NOT NULL,
    retry_after timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);
