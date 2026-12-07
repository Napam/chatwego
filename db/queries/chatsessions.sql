-- name: ListChatSessions :many
SELECT
  *
FROM
  chat_sessions
ORDER BY
  updated_at DESC;

-- name: GetSessionById :one
SELECT
  *
FROM
  chat_sessions
WHERE
  id = ?;

-- name: CreateChatSession :one
INSERT INTO
  chat_sessions (id, title, created_at, updated_at)
VALUES
  (?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
RETURNING
  *;

-- name: UpdateChatSessionTitle :execrows
-- The compare-and-set covers the visible title, the row revision, and the
-- title provenance stored in metadata (empty = fallback, "user" = renamed,
-- "generated" = model-written). Checking provenance keeps a manual rename
-- that happens to equal the fallback text from being overwritten by an auto
-- title, and keeps an already-generated title from running again.
UPDATE chat_sessions
SET
  title = sqlc.arg(title),
  metadata = sqlc.arg(metadata),
  updated_at = CURRENT_TIMESTAMP
WHERE
  id = sqlc.arg(id)
  AND COALESCE(title, '') = sqlc.arg(old_title)
  AND updated_at = sqlc.arg(old_updated_at)
  AND COALESCE(metadata, '') = sqlc.arg(old_metadata);

-- name: DeleteChatSession :exec
DELETE FROM chat_sessions
WHERE
  id = ?;

-- name: CreateChatMessage :one
INSERT INTO
  chat_messages (session_id, type, content, reasoning, tool_calls, tool_call_id, created_at)
VALUES
  (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
RETURNING
  *;

-- name: GetFirstUserMessage :one
SELECT
  content
FROM
  chat_messages
WHERE
  session_id = ?
  AND type = 'user'
ORDER BY
  id ASC
LIMIT
  1;

-- name: GetMessagesBySession :many
-- Order by id (the monotonic rowid), not created_at: CURRENT_TIMESTAMP has
-- one-second resolution, so every message written during one reply shares a
-- timestamp and would come back in an undefined order.
SELECT
  *
FROM
  chat_messages
WHERE
  session_id = ?
ORDER BY
  id ASC;
