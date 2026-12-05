-- People's profile photos.
--
-- The bytes live in the object store, not Clerk, so Shadway owns them: a photo
-- a person uploads or one read from their connected mailbox. One photo per
-- person per workspace, keyed by their actor. Replacing a photo writes a new
-- object under a new key, so a signed link already handed out never shows a
-- different picture than the one it was minted for.
create table person_photos (
  actor_id     text        primary key references actors (id) on delete cascade,
  org_id       text        not null references organizations (id),
  object_key   text        not null unique check (length(object_key) between 1 and 300),
  content_type text        not null check (content_type in ('image/jpeg', 'image/png', 'image/webp', 'image/gif')),
  size_bytes   integer     not null check (size_bytes between 1 and 2097152),
  -- Where the photo came from. A mailbox photo never replaces an upload.
  source       text        not null check (source in ('upload', 'gmail', 'outlook')),
  updated_at   timestamptz not null default now()
);
create index person_photos_org_idx on person_photos (org_id);
