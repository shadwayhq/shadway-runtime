create index sms_send_message_owner_idx
on sms_send_intents (org_id,mode,(result->'output'->>'message_id'))
where result->>'ok'='true';
