-- name: RulesCustomized :one
select exists (select 1 from workspace_rule_settings where org_id = @org_id and mode = @mode);

-- name: MarkRulesCustomized :exec
insert into workspace_rule_settings (org_id, mode, updated_by)
values (@org_id, @mode, @updated_by)
on conflict (org_id, mode) do update set updated_by = excluded.updated_by, updated_at = now();

-- name: LockRuleSettings :exec
-- Serializes edits to one workspace's rules, so positions stay unique.
select pg_advisory_xact_lock(hashtextextended('workspace_rules:' || @org_id::text || ':' || @mode::text, 0));

-- name: ListWorkspaceRules :many
select * from workspace_rules where org_id = @org_id and mode = @mode order by position, id;

-- name: GetWorkspaceRule :one
select * from workspace_rules where id = @id and org_id = @org_id and mode = @mode;

-- name: InsertWorkspaceRule :one
insert into workspace_rules (id, org_id, mode, position, rule, created_by, updated_by)
values (@id, @org_id, @mode, @position, @rule, @created_by, @created_by)
returning *;

-- name: UpdateWorkspaceRule :one
update workspace_rules set rule = @rule, updated_by = @updated_by, updated_at = now()
where id = @id and org_id = @org_id and mode = @mode
returning *;

-- name: DeleteWorkspaceRule :execrows
delete from workspace_rules where id = @id and org_id = @org_id and mode = @mode;

-- name: NextRulePosition :one
select coalesce(max(position) + 1, 0)::int from workspace_rules where org_id = @org_id and mode = @mode;

-- name: ListCompanyLists :many
select * from company_lists where org_id = @org_id and mode = @mode order by name, id;

-- name: GetCompanyList :one
select * from company_lists where id = @id and org_id = @org_id and mode = @mode;

-- name: InsertCompanyList :one
insert into company_lists (id, org_id, mode, name, domains, created_by)
values (@id, @org_id, @mode, @name, @domains, @created_by)
returning *;

-- name: UpdateCompanyList :one
update company_lists set name = @name, domains = @domains, updated_at = now()
where id = @id and org_id = @org_id and mode = @mode
returning *;

-- name: DeleteCompanyList :execrows
delete from company_lists where id = @id and org_id = @org_id and mode = @mode;

-- name: CompanyListsWithDomains :many
-- The lists any of these email domains is on.
select id, domains from company_lists
where org_id = @org_id and mode = @mode and domains && @domains::text[];

-- name: InsertRuleDecision :exec
insert into rule_decisions (id, org_id, mode, rule_id, task_id, operation_id, effect_index, need_id, outcome, summary, remember)
values (@id, @org_id, @mode, @rule_id, @task_id, @operation_id, @effect_index, @need_id, @outcome, @summary, @remember)
on conflict (operation_id, effect_index) where operation_id is not null and effect_index is not null do nothing;

-- name: ResolveRuleDecision :one
update rule_decisions set resolution = @resolution, decided_by = @decided_by, resolved_at = @resolved_at
where need_id = @need_id and resolution is null
returning org_id, mode, remember;

-- name: RuleDecisionCounts :many
-- How often each rule stopped a change since a time, by outcome.
select rule_id, outcome, count(*)::int as n from rule_decisions
where org_id = @org_id and mode = @mode and created_at >= @since
group by rule_id, outcome;

-- name: RecentRuleDecisions :many
-- A rule's latest stops, with who answered and the job's title, so people read
-- names rather than ids.
select d.*, coalesce(a.display_name, '')::text as decided_by_name,
  coalesce((select nullif(th.title, '') from threads th where th.mandate_id = t.mandate_id order by th.created_at limit 1), m.objective, '')::text as job_title
from rule_decisions d
left join actors a on a.id = d.decided_by
left join tasks t on t.task_id = d.task_id
left join mandates m on m.id = t.mandate_id
where d.org_id = @org_id and d.mode = @mode and d.rule_id = @rule_id
order by d.created_at desc, d.id desc
limit @row_limit;

-- name: JobRuleFacts :one
-- What the rules read about a job: who started it, when it is due, and the
-- teams its owner is on.
select m.deadline, coalesce(fu.external_user_id, '')::text as owner_user_id,
  coalesce((select array_agg(rm.role_id order by rm.role_id) from workspace_role_members rm
            where rm.org_id = m.org_id and rm.mode = m.mode and rm.user_id = fu.external_user_id), '{}')::text[] as teams
from tasks t
join mandates m on m.id = t.mandate_id
left join lateral (
  select external_user_id from federated_users where actor_id = m.created_by order by provider limit 1
) fu on true
where t.task_id = @task_id;

-- name: ConnectedAccounts :many
select connector_id, account_label::text as account from connections
where org_id = @org_id and mode = @mode and status = 'active' and coalesce(account_label, '') <> '';

-- name: ClaimedEmailDomains :many
select domain from email_domain_claims where org_id = @org_id and mode = @mode;

-- name: KnownContactValues :many
select value from contact_identities where org_id = @org_id and mode = @mode and value = any(@values::text[]);

-- name: RememberContact :exec
-- Records an address Shadway has contacted, unless it is already known.
with c as (
  insert into contacts (id, org_id, mode)
  select @contact_id, @org_id, @mode
  where not exists (
    select 1 from contact_identities where org_id = @org_id and mode = @mode and kind = @kind and value = @value
  )
  returning id
)
insert into contact_identities (id, org_id, mode, contact_id, kind, value, first_seen_at)
select @identity_id, @org_id, @mode, c.id, @kind, @value, now() from c
on conflict (org_id, mode, kind, value) do nothing;

-- name: PersonNames :many
-- The names of people in a workspace, by sign-in user id.
select fu.external_user_id::text as user_id, a.display_name
from federated_users fu join actors a on a.id = fu.actor_id
where fu.organization_id = @org_id and fu.external_user_id = any(@user_ids::text[]);

-- name: ContactNames :many
-- The names of contacts, by canonical address.
select ci.value, c.display_name
from contact_identities ci join contacts c on c.id = ci.contact_id
where ci.org_id = @org_id and ci.mode = @mode and ci.value = any(@values::text[]) and c.display_name <> '';

-- name: InsertRuleCheck :exec
insert into rule_checks (id, org_id, mode, task_id, facts, checked_at)
values (@id, @org_id, @mode, @task_id, @facts, @checked_at);

-- name: RecentRuleChecks :many
select facts from rule_checks
where org_id = @org_id and mode = @mode and checked_at >= @since
order by checked_at desc
limit @row_limit;

-- name: WorkspacePeople :many
-- Everyone signed in to a workspace, by sign-in user id.
select fu.external_user_id::text as user_id, a.display_name
from federated_users fu join actors a on a.id = fu.actor_id
where fu.organization_id = @org_id
order by a.display_name, fu.external_user_id
limit 500;

-- name: MandateRuleFacts :one
-- Who started a job and the teams they are on, by mandate.
select coalesce(fu.external_user_id, '')::text as owner_user_id,
  coalesce((select array_agg(rm.role_id order by rm.role_id) from workspace_role_members rm
            where rm.org_id = m.org_id and rm.mode = m.mode and rm.user_id = fu.external_user_id), '{}')::text[] as teams,
  m.deadline
from mandates m
left join lateral (
  select external_user_id from federated_users where actor_id = m.created_by order by provider limit 1
) fu on true
where m.id = @mandate_id and m.org_id = @org_id and m.mode = @mode;

-- name: RulesForNeeds :many
-- The workspace rule that raised each of these needs, for the ones a rule
-- raised.
select need_id::text as need_id, rule_id from rule_decisions
where org_id = @org_id and need_id = any(@need_ids::text[]);
