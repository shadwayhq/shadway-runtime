-- Corrections are additive COGS adjustments, never rewritten history or local
-- customer invoice calculations. Preserve the original accounting scope/time.
create function validate_provider_cost_correction_scope() returns trigger language plpgsql as $$
declare original provider_costs;
begin
 if new.correction_of is null then return new; end if;
 if new.correction_of = new.operation_id then
  raise exception 'provider cost cannot correct itself';
 end if;
 select * into original from provider_costs where operation_id=new.correction_of;
 if not found then raise exception 'provider cost correction target missing'; end if;
 if (new.org_id,new.mode,new.provider,new.kind,new.currency,new.occurred_at,new.resource_id,coalesce(nullif(new.source_operation_id,''),new.operation_id))
 is distinct from
 (original.org_id,original.mode,original.provider,original.kind,original.currency,original.occurred_at,original.resource_id,coalesce(nullif(original.source_operation_id,''),original.operation_id)) then
  raise exception 'provider cost correction scope mismatch';
 end if;
 return new;
end;
$$;
create trigger provider_cost_correction_scope before insert on provider_costs
 for each row execute function validate_provider_cost_correction_scope();

create index provider_cost_known_corrections on provider_costs(correction_of)
 where correction_of is not null and cost_known;

-- Legacy micros readers must see negative correction deltas too. Base costs
-- remain nonnegative; the correction trigger validates every negative adjustment.
alter table provider_costs drop constraint provider_costs_amount_micros_check;
alter table provider_costs add constraint provider_cost_micros_nonnegative_base
 check (amount_micros >= 0 or correction_of is not null);
alter table provider_costs add constraint provider_cost_decimal_nonnegative_base
 check (amount_decimal is null or amount_decimal >= 0 or correction_of is not null);
