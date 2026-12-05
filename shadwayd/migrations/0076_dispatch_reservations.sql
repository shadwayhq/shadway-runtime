-- Freeze the authorization identity with every exposure component. Existing
-- reservations retain their original identity and remain reconcilable.
alter table usage_reservations
 add column dispatch_id text not null default '',
 add column dispatch_hash text not null default '',
 add constraint usage_reservation_dispatch_pair check (
  (dispatch_id='' and dispatch_hash='') or
  (dispatch_id<>'' and dispatch_hash ~ '^[0-9a-f]{64}$')
 );
create index usage_reservations_dispatch on usage_reservations(org_id,dispatch_id)
 where dispatch_id<>'';
create function protect_reservation_dispatch() returns trigger language plpgsql as $$
begin
 if (new.dispatch_id,new.dispatch_hash) is distinct from (old.dispatch_id,old.dispatch_hash) then
  raise exception 'reservation dispatch identity is immutable';
 end if;
 return new;
end;
$$;
create trigger usage_reservations_dispatch_immutable before update on usage_reservations
 for each row execute function protect_reservation_dispatch();
