-- Protected subjects may span live and test actors, but their slots and standing
-- consent must not. Split every existing slot by mode, then make mode part of the
-- durable identity used by values, blobs, and disclosure rules.

alter table protected.slots
  add column mode text check (mode in ('live', 'test'));

-- Choose the mode of the current value when possible. Empty/blob-only slots use
-- their newest stored object; a truly empty legacy slot is conservatively live.
update protected.slots s
set mode = coalesce(
  (select v.mode from protected.values v where v.id = s.current_value_id),
  (select v.mode from protected.values v where v.slot_id = s.id order by v.version desc limit 1),
  (select b.mode from protected.blobs b where b.slot_id = s.id order by b.version desc limit 1),
  'live'
);

alter table protected.slots alter column mode set not null;
alter table protected.slots drop constraint slots_subject_id_key_key;

-- Create a second slot only where objects of the opposite mode actually exist.
-- Hex is a valid subset of the protected id alphabet, so the derived duplicate
-- ids satisfy the existing id constraint without requiring an extension.
insert into protected.slots (id, subject_id, mode, key, current_value_id, created_at, updated_at)
select distinct 'pslt_' || upper(substr(md5(s.id || ':' || objects.mode), 1, 26)),
       s.subject_id, objects.mode, s.key, null, s.created_at, s.updated_at
from protected.slots s
join (
  select slot_id, mode from protected.values
  union
  select slot_id, mode from protected.blobs
) objects on objects.slot_id = s.id
where objects.mode <> s.mode;

update protected.values v
set slot_id = target.id
from protected.slots original
join protected.slots target
  on target.subject_id = original.subject_id and target.key = original.key
where v.slot_id = original.id and v.mode <> original.mode and target.mode = v.mode;

-- Aliases are pinned to immutable values. Keep their denormalized slot pointer
-- beside the value when a mixed legacy slot is split, or a resumed task would
-- mint a second alias for the new slot while retaining the stale first one.
update protected.aliases a
set slot_id = v.slot_id
from protected.values v
where a.value_id = v.id and a.slot_id <> v.slot_id;

update protected.blobs b
set slot_id = target.id
from protected.slots original
join protected.slots target
  on target.subject_id = original.subject_id and target.key = original.key
where b.slot_id = original.id and b.mode <> original.mode and target.mode = b.mode;

-- Rebuild version links inside each newly isolated slot. A legacy cross-mode put
-- may have linked a live version to a test successor; those links must disappear.
update protected.values set superseded_by = null;
with successors as (
  select id, lead(id) over (partition by slot_id order by version) as next_id
  from protected.values
)
update protected.values v
set superseded_by = successors.next_id
from successors
where v.id = successors.id and successors.next_id is not null;

update protected.blobs set superseded_by = null;
with successors as (
  select id, lead(id) over (partition by slot_id order by version) as next_id
  from protected.blobs
)
update protected.blobs b
set superseded_by = successors.next_id
from successors
where b.id = successors.id and successors.next_id is not null;

update protected.slots s
set current_value_id = (
  select v.id from protected.values v
  where v.slot_id = s.id
  order by v.version desc
  limit 1
);

alter table protected.slots
  add constraint slots_subject_mode_key_key unique (subject_id, mode, key);
create index slots_subject_mode_idx on protected.slots (subject_id, mode, updated_at desc);

alter table protected.consent_rules
  add column mode text check (mode in ('live', 'test'));

-- A legacy rule remains attached only to the mode the slot represented when the
-- migration ran. Copying it into another mode would preserve the unsafe implicit
-- escalation this migration exists to remove.
update protected.consent_rules r
set mode = s.mode
from protected.slots s
where s.id = r.slot_id;

alter table protected.consent_rules alter column mode set not null;
create index consent_rules_subject_mode_idx
  on protected.consent_rules (subject_id, mode, created_at desc);
