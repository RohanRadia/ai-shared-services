-- Personal context layer, schema v1.
-- One Postgres database. Raw rows land before anything is derived from them.
-- Embeddings are 768-dimensional: gemini-embedding-001 at outputDimensionality
-- 768, and the local feature-hash embedder uses the same width.

CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pgcrypto;

CREATE TABLE raw_items (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source            text NOT NULL,
    source_id         text NOT NULL,
    payload           jsonb NOT NULL,
    content_hash      text NOT NULL,
    received_at       timestamptz NOT NULL,
    landed_at         timestamptz NOT NULL DEFAULT now(),
    process_status    text NOT NULL DEFAULT 'pending'
                      CHECK (process_status IN ('pending', 'processing', 'done', 'failed')),
    process_attempts  integer NOT NULL DEFAULT 0,
    process_error     text,
    claimed_at        timestamptz,
    claim_token       uuid,
    processed_at      timestamptz,
    UNIQUE (source, source_id)
);

-- The processor claims from this set. Done rows stay out of the index.
CREATE INDEX raw_items_claim_idx ON raw_items (landed_at)
    WHERE process_status IN ('pending', 'failed', 'processing');

-- Per-source resume point. The shape of cursor is owned by the connector.
-- Email stores {"mailboxes":{"INBOX":{"uid_validity":N,"uid":N,"modseq":N}}}.
CREATE TABLE checkpoints (
    source      text PRIMARY KEY,
    cursor      jsonb NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now()
);

-- One row per source. lag_seconds is staleness: seconds since last_success_at,
-- refreshed whenever the row is written. NULL means the source has never succeeded.
CREATE TABLE source_health (
    source            text PRIMARY KEY,
    status            text NOT NULL DEFAULT 'unknown',
    last_success_at   timestamptz,
    last_error_at     timestamptz,
    last_error        text,
    last_run_landed   integer NOT NULL DEFAULT 0,
    items_landed      bigint NOT NULL DEFAULT 0,
    lag_seconds       bigint,
    updated_at        timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE people (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    display_name  text NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

-- A handle that belongs to one person: email, phone, WhatsApp JID, WhatsApp LID.
-- Nothing is merged automatically. confirmed is true for the owner's own handles
-- and for links a person later accepts. Unconfirmed rows are the evening queue.
CREATE TABLE identities (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    person_id   uuid NOT NULL REFERENCES people (id) ON DELETE RESTRICT,
    kind        text NOT NULL,
    value       text NOT NULL,
    display     text,
    confidence  real NOT NULL DEFAULT 1,
    confirmed   boolean NOT NULL DEFAULT false,
    source      text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (kind, value)
);

CREATE INDEX identities_person_idx ON identities (person_id);

CREATE TABLE documents (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    raw_item_id   uuid NOT NULL UNIQUE REFERENCES raw_items (id) ON DELETE CASCADE,
    source        text NOT NULL,
    source_id     text NOT NULL,
    kind          text NOT NULL,
    thread_id     text,
    title         text NOT NULL DEFAULT '',
    body          text NOT NULL DEFAULT '',
    occurred_at   timestamptz NOT NULL,
    person_id     uuid REFERENCES people (id) ON DELETE SET NULL,
    metadata      jsonb NOT NULL DEFAULT '{}',
    embedding     vector(768),
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    UNIQUE (source, source_id)
);

ALTER TABLE documents ADD COLUMN search_vector tsvector
    GENERATED ALWAYS AS (
        setweight(to_tsvector('english', coalesce(title, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(body, '')), 'B')
    ) STORED;

CREATE INDEX documents_search_idx ON documents USING gin (search_vector);
CREATE INDEX documents_embedding_idx ON documents USING hnsw (embedding vector_cosine_ops);
CREATE INDEX documents_occurred_idx ON documents (occurred_at DESC);
CREATE INDEX documents_source_idx ON documents (source, occurred_at DESC);
CREATE INDEX documents_thread_idx ON documents (thread_id);
CREATE INDEX documents_person_idx ON documents (person_id, occurred_at DESC);

-- Task state machine: proposed -> accepted -> waiting -> done, plus cancelled.
-- waiting carries who we are blocked on and when to chase.
CREATE TABLE tasks (
    id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    title                 text NOT NULL,
    body                  text NOT NULL DEFAULT '',
    state                 text NOT NULL DEFAULT 'proposed'
                          CHECK (state IN ('proposed', 'accepted', 'waiting', 'done', 'cancelled')),
    waiting_on_person_id  uuid REFERENCES people (id) ON DELETE SET NULL,
    waiting_until         timestamptz,
    chase_after           timestamptz,
    last_chased_at        timestamptz,
    chase_count           integer NOT NULL DEFAULT 0,
    evidence              jsonb NOT NULL DEFAULT '[]',
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX tasks_state_idx ON tasks (state, chase_after);

CREATE TABLE task_events (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    task_id      uuid NOT NULL REFERENCES tasks (id) ON DELETE CASCADE,
    from_state   text,
    to_state     text NOT NULL,
    reason       text,
    document_id  uuid REFERENCES documents (id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX task_events_task_idx ON task_events (task_id, created_at);

-- Monotonic feed for an agent heartbeat: changes_since(cursor).
CREATE TABLE change_log (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    entity      text NOT NULL,
    entity_id   uuid NOT NULL,
    source      text,
    op          text NOT NULL,
    summary     text,
    created_at  timestamptz NOT NULL DEFAULT now()
);
