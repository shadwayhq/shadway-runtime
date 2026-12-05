-- Wake open streams the moment something they follow changes, instead of
-- making every stream poll the database once a second.
--
-- Each API process holds one LISTEN connection and fans a notification out to
-- the streams it serves; the stream then reads the table as before. The
-- notification is only a wake-up signal, never the data: the table stays the
-- source of truth, so ordering, Last-Event-ID resume and gap recovery work
-- exactly as they did under polling, and a notification lost while a listener
-- reconnects only delays a stream to its backstop poll. NOTIFY is delivered at
-- commit, so a woken stream always finds the row that woke it, and repeats of
-- the same payload inside one transaction collapse into one delivery.

-- event_appended carries "org_id|mode|mandate_id": enough to wake both the
-- mandate's stream and its workspace's stream, and nothing a stream could
-- mistake for data.
create function event_appended_notify() returns trigger as $$
begin
  perform pg_notify('event_appended', new.org_id || '|' || new.mode || '|' || new.mandate_id);
  return null;
end;
$$ language plpgsql;

create trigger events_appended_notify
  after insert on events
  for each row execute function event_appended_notify();

-- thread_changed carries the thread id whenever its version advances, which
-- is every saved change a thread stream shows (narration included).
create function thread_changed_notify() returns trigger as $$
begin
  if new.version is distinct from old.version then
    perform pg_notify('thread_changed', new.id);
  end if;
  return null;
end;
$$ language plpgsql;

create trigger threads_changed_notify
  after update on threads
  for each row execute function thread_changed_notify();
