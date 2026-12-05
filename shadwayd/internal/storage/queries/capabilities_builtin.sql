-- Built-in capabilities are the platform-owned catalog entries a managed
-- provider binding activates (email.send, email.get_delivery,
-- mailbox.read_thread). Unlike customer-created capabilities they carry
-- built_in = true, and catalog activation upserts them idempotently at startup.

-- UpsertBuiltInCapabilityHead ensures the capability head exists and is marked
-- built-in, returning the surviving head plus whether this call inserted it.
-- A fresh head still needs its first revision inserted by the caller.
-- name: UpsertBuiltInCapabilityHead :one
insert into capabilities (id, org_id, mode, name, built_in)
values ($1, $2, $3, $4, true)
on conflict (org_id, mode, name) do update set built_in = true
returning *, (xmax = 0) as inserted;
