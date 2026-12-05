-- A frame lives as long as the workspace keeps browser history, then its image
-- and row are deleted together. The date is fixed when the frame is stored, so
-- a later change to the workspace's retention applies to new frames only, the
-- same rule call recordings follow. 90 days is the default until workspaces
-- can choose (30, 90 or 365, as for calls).
alter table browser_frames
  add column retain_until timestamptz not null default now() + interval '90 days';

create index browser_frames_retain_until_idx on browser_frames (retain_until);
