-- Synthetic Antigravity conversation database. No real database was read;
-- see adapter_antigravity.go and SOURCE.txt.
CREATE TABLE IF NOT EXISTS conversation (
  id text PRIMARY KEY,
  version text NOT NULL,
  title text,
  time_created integer NOT NULL,
  time_updated integer NOT NULL
);

CREATE TABLE IF NOT EXISTS message (
  id text PRIMARY KEY,
  conversation_id text NOT NULL,
  time_created integer NOT NULL,
  time_updated integer NOT NULL,
  data text NOT NULL
);

CREATE TABLE IF NOT EXISTS part (
  id text PRIMARY KEY,
  message_id text NOT NULL,
  conversation_id text NOT NULL,
  time_created integer NOT NULL,
  time_updated integer NOT NULL,
  data text NOT NULL
);

CREATE INDEX IF NOT EXISTS message_conversation_time_created_id_idx
  ON message (conversation_id, time_created, id);

CREATE INDEX IF NOT EXISTS part_message_id_id_idx ON part (message_id, id);
