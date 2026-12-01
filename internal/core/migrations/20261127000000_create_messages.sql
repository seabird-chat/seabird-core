-- Create the tables that give messages seabird IDs. Only IDs and authors are
-- kept, never what a message said. A message has a copy for each place a chat
-- service has it, such as the relayed copies of a message in a channel group,
-- and for each part it was split into. Copies are in a backend channel, or with
-- a user for private conversations, and never both. The author is unset until
-- it is known.
CREATE TABLE seabird_messages (
  id TEXT PRIMARY KEY NOT NULL,
  author_user_id TEXT REFERENCES seabird_users (id),
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX seabird_messages_created_at ON seabird_messages (created_at);

CREATE TABLE seabird_message_copies (
  message_id TEXT NOT NULL REFERENCES seabird_messages (id) ON DELETE CASCADE,
  backend_id TEXT NOT NULL REFERENCES seabird_backends (id),
  channel_id TEXT REFERENCES seabird_channels (id),
  user_id TEXT REFERENCES seabird_users (id),
  native_id TEXT NOT NULL,
  part INTEGER NOT NULL DEFAULT 0,
  CONSTRAINT message_copy_location CHECK ((channel_id IS NULL) <> (user_id IS NULL)),
  CONSTRAINT message_copy_unique UNIQUE (backend_id, native_id)
);

CREATE INDEX seabird_message_copies_message_id ON seabird_message_copies (message_id);
