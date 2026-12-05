-- Evidence becomes a located span of an artifact.
--
-- Before this migration an evidence row was artifact metadata with no bytes
-- behind it. From here on an artifact (0020) holds the object and an evidence
-- row points into it: artifact_id names the object, locator addresses the
-- span, excerpt holds the span's text (bounded), and the source_class /
-- authenticity / directness columns record the span's epistemic quality as
-- the runtime computed it. classification is copied from the artifact so a
-- reader can label anything that cites the evidence without a join.
--
-- The 0004 columns stay so existing readers keep working. For a new row the
-- writer fills type, title, content_type, size_bytes, and sha256 from the
-- artifact. content_ref is deprecated: new rows leave it null.
--
-- No evidence row is created automatically for a whole artifact. Citing an
-- entire object requires a locator with whole_document = true, written by a
-- caller that decided the entire object backs a claim.

alter table evidence
  add column artifact_id        text references artifacts (id),
  add column representation_id  text references artifact_representations (id),
  add column locator            jsonb,
  add column excerpt            text not null default '' check (length(excerpt) <= 4000),
  add column source_class       text not null default 'general_web'
    check (source_class in ('signed_agreement', 'government_authority', 'institution_policy', 'account_record', 'correspondence', 'user_provided_document', 'internal_record', 'secondary', 'general_web')),
  add column authenticity       text not null default 'unverified'
    check (authenticity in ('verified_origin', 'verified_counterparty', 'user_supplied_unverified', 'unverified')),
  add column directness         text not null default 'primary'
    check (directness in ('primary', 'reported', 'derived')),
  add column classification     text not null default 'internal'
    check (classification in ('public', 'internal', 'confidential', 'restricted')),
  add column task_id            text references tasks (task_id),
  add column operation_id       text not null default '',
  add column created_by_kind    text not null default 'ingress'
    check (created_by_kind in ('resolver', 'planner', 'human', 'ingress')),
  add column counterparty_id    text references counterparties (id),
  add column origin_group       text not null default '';

-- Every legacy row was backfilled as an artifact in 0020 under the same id
-- body, so the link is a string rewrite. A legacy row cites its whole object;
-- the legacy flag inside the locator marks that the span was not chosen by a
-- writer. The append-only trigger is bypassed for this one backfill and
-- re-enabled immediately after.
alter table evidence disable trigger evidence_append_only;
update evidence
set artifact_id = 'art_' || substr(id, 5),
    locator = jsonb_build_object('artifact_id', 'art_' || substr(id, 5), 'whole_document', true, 'legacy', true),
    source_class = case produced_by when 'human' then 'user_provided_document' else 'correspondence' end,
    authenticity = case produced_by when 'human' then 'user_supplied_unverified' else 'unverified' end,
    created_by_kind = case produced_by when 'execution' then 'planner' else produced_by end
where artifact_id is null;
alter table evidence enable trigger evidence_append_only;

alter table evidence
  alter column artifact_id set not null,
  alter column locator set not null;

create index evidence_artifact_idx on evidence (artifact_id);
