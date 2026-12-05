-- Artifacts: the immutable objects a mandate fetches while it works (email
-- messages, attachments, web pages, documents), the blobs that hold their
-- bytes, the representations derived from them (extracted text), and the
-- relations between them.
--
-- Bytes live in the object store. This schema holds identity, provenance,
-- security metadata, and derived text. An artifact row is inserted only after
-- its bytes are in the object store, so a ready artifact always has a blob.
--
-- Artifacts are not evidence. Evidence (0004, extended in 0021) is a located
-- span of an artifact that backs a specific claim. One artifact backs many
-- evidence rows.

-- ── blobs ────────────────────────────────────────────────────────────────────
-- One row per distinct byte sequence per organization. Bytes are deduplicated
-- within an organization only: two tenants that fetch the same public PDF get
-- two blobs. object_key is the key in the bucket; the bucket name is
-- configuration. state is 'missing' only for legacy rows whose bytes were never
-- stored. A blob holds no media type or filename: identical bytes arrive under
-- different declared types, and those belong to the artifact.
create table blobs (
  id          text        primary key check (id ~ '^blb_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id      text        not null references organizations (id),
  sha256      text        not null check (sha256 ~ '^[a-f0-9]{64}$'),
  size_bytes  bigint      not null check (size_bytes >= 0),
  object_key  text        not null,
  state       text        not null default 'ready' check (state in ('ready', 'missing')),
  legacy      boolean     not null default false,
  created_at  timestamptz not null default now(),
  unique (org_id, sha256)
);

-- ── artifacts ────────────────────────────────────────────────────────────────
-- Append-only. The dedupe key is (org, mode, mandate, sha256, source instance,
-- external id, version). external_id and version are never null: an unknown
-- value is stored as '' so the unique constraint always applies.
--
-- classification, audience, and accessed_as are the security metadata the
-- source reported at fetch time. They are copied onto every evidence row and
-- assertion derived from the artifact, and the model cannot lower them.
--
-- state is 'ready' when blob_id is set and 'missing' otherwise; the check
-- constraint enforces that pairing. Only legacy rows are ever 'missing'.
create table artifacts (
  id                 text        primary key check (id ~ '^art_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  org_id             text        not null references organizations (id),
  mode               text        not null check (mode in ('live', 'test')),
  mandate_id         text        not null references mandates (id),
  task_id            text        references tasks (task_id),
  kind               text        not null check (kind in ('document', 'email_message', 'email_attachment', 'web_page', 'chat_message', 'structured_record', 'image', 'screenshot', 'transcript', 'other')),
  media_type         text        not null check (length(media_type) between 1 and 255),
  filename           text        not null default '' check (length(filename) <= 500),
  size_bytes         bigint      not null check (size_bytes >= 0),
  sha256             text        not null check (sha256 ~ '^[a-f0-9]{64}$'),
  blob_id            text        references blobs (id),
  source_instance_id text        not null check (length(source_instance_id) between 1 and 200),
  external_id        text        not null default '' check (length(external_id) <= 1000),
  version            text        not null default '' check (length(version) <= 200),
  uri                text        not null default '' check (length(uri) <= 2000),
  retrieved_at       timestamptz not null,
  parent_artifact_id text        references artifacts (id),
  classification     text        not null check (classification in ('public', 'internal', 'confidential', 'restricted')),
  audience           jsonb       not null default '[]',
  accessed_as        text        not null default '',
  state              text        not null default 'ready' check (state in ('ready', 'missing')),
  operation_id       text        not null default '',
  legacy_evidence_id text        references evidence (id),
  created_at         timestamptz not null default now(),
  check ((state = 'ready') = (blob_id is not null)),
  unique (org_id, mode, mandate_id, sha256, source_instance_id, external_id, version)
);
create index artifacts_mandate_idx on artifacts (org_id, mode, mandate_id, created_at desc, id desc);
create index artifacts_blob_idx on artifacts (blob_id);
create trigger artifacts_append_only
  before update or delete on artifacts
  for each row execute function append_only();

-- ── artifact_representations ─────────────────────────────────────────────────
-- Something derived from an artifact by a named, versioned processor. text is
-- the full extracted text up to the store's inline limit; the blob holds the
-- complete text when it is longer. page is the 1-based page number for one
-- page of a paginated original and 0 for the whole artifact; it is never null,
-- so the unique constraint below holds on PostgreSQL 14 without
-- "nulls not distinct". text_search backs keyword search over extracted text.
create table artifact_representations (
  id          text        primary key check (id ~ '^rep_[0-9A-HJKMNP-TV-Z]{20,32}$'),
  artifact_id text        not null references artifacts (id),
  org_id      text        not null references organizations (id),
  mode        text        not null check (mode in ('live', 'test')),
  kind        text        not null check (kind in ('extracted_text', 'markdown', 'page_image', 'highlights', 'canonical_json')),
  media_type  text        not null check (length(media_type) between 1 and 255),
  blob_id     text        references blobs (id),
  size_bytes  bigint      not null check (size_bytes >= 0),
  sha256      text        not null check (sha256 ~ '^[a-f0-9]{64}$'),
  processor   text        not null check (length(processor) between 1 and 200),
  page        integer     not null default 0 check (page >= 0),
  text        text        not null default '',
  text_search tsvector    generated always as (to_tsvector('simple', left(text, 200000))) stored,
  created_at  timestamptz not null default now(),
  unique (artifact_id, kind, processor, page)
);
create index artifact_representations_artifact_idx on artifact_representations (artifact_id, kind, page);
create index artifact_representations_text_idx on artifact_representations using gin (text_search);
create trigger artifact_representations_append_only
  before update or delete on artifact_representations
  for each row execute function append_only();

-- ── artifact_relations ───────────────────────────────────────────────────────
-- Directed links between artifacts. Direction reads from → to: an attachment
-- is attachment_of its message. Both artifacts must belong to the same
-- organization; the store checks that before inserting.
create table artifact_relations (
  from_id    text        not null references artifacts (id),
  to_id      text        not null references artifacts (id),
  kind       text        not null check (kind in ('attachment_of', 'derived_from', 'version_of', 'extracted_from', 'screenshot_of')),
  created_at timestamptz not null default now(),
  primary key (from_id, to_id, kind)
);
create index artifact_relations_to_idx on artifact_relations (to_id);

-- ── legacy evidence backfill ─────────────────────────────────────────────────
-- Every 0004 evidence row becomes an artifact so evidence can reference
-- artifacts by id from 0021 on. The artifact id reuses the evidence id's body
-- under the art_ prefix, so the mapping is reversible without a lookup table.
--
-- A legacy row with a sha256 gets a legacy blob. The blob's object_key is the
-- row's content_ref; this migration does not verify that the object exists.
-- The blob is 'ready' when content_ref is set and 'missing' when it is null.
--
-- A legacy row without a sha256 gets no blob, because blobs are keyed by hash.
-- Its artifact is inserted with state 'missing', and its sha256 column holds
-- the hash of the evidence id as a placeholder. legacy_evidence_id identifies
-- every backfilled row.
insert into blobs (id, org_id, sha256, size_bytes, object_key, state, legacy, created_at)
select distinct on (e.org_id, e.sha256)
  'blb_' || substr(e.id, 5),
  e.org_id,
  e.sha256,
  coalesce(e.size_bytes, 0),
  coalesce(e.content_ref, ''),
  case when e.content_ref is null then 'missing' else 'ready' end,
  true,
  e.created_at
from evidence e
where e.sha256 is not null
order by e.org_id, e.sha256, e.created_at, e.id
on conflict (org_id, sha256) do nothing;

insert into artifacts (
  id, org_id, mode, mandate_id, kind, media_type, filename, size_bytes, sha256, blob_id,
  source_instance_id, external_id, version, uri, retrieved_at, classification,
  state, legacy_evidence_id, created_at
)
select
  'art_' || substr(e.id, 5),
  e.org_id,
  e.mode,
  e.mandate_id,
  case e.type
    when 'document' then 'document'
    when 'email' then 'email_message'
    when 'recording' then 'transcript'
    when 'api_response' then 'structured_record'
    when 'webpage' then 'web_page'
    when 'image' then 'image'
    else 'other'
  end,
  case when e.content_type = '' then 'application/octet-stream' else e.content_type end,
  left(e.title, 500),
  coalesce(e.size_bytes, 0),
  coalesce(e.sha256, encode(sha256(convert_to(e.id, 'UTF8')), 'hex')),
  case when b.state = 'ready' then b.id else null end,
  'src_legacy',
  e.id,
  '',
  '',
  e.created_at,
  'internal',
  case when b.state = 'ready' then 'ready' else 'missing' end,
  e.id,
  e.created_at
from evidence e
left join blobs b on b.org_id = e.org_id and b.sha256 = e.sha256;
