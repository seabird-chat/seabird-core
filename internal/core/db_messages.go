package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/georgysavva/scany/v2/sqlscan"
	"github.com/ncruces/go-sqlite3"
)

// Message is a message as plugins know it, as stored in seabird_messages. Only
// who wrote it is kept, never what it said. AuthorUserID is nil until it is
// known.
type Message struct {
	ID           string    `db:"id"`
	AuthorUserID *string   `db:"author_user_id"`
	CreatedAt    time.Time `db:"created_at"`
}

// MessageCopy is a message as a backend has it, as stored in
// seabird_message_copies. A message sent in several parts has a copy for each,
// numbered from 0 in the order they were sent. ChannelID is set for messages in
// a backend channel, and UserID instead for private ones.
type MessageCopy struct {
	MessageID string  `db:"message_id"`
	BackendID string  `db:"backend_id"`
	ChannelID *string `db:"channel_id"`
	UserID    *string `db:"user_id"`
	NativeID  string  `db:"native_id"`
	Part      int     `db:"part"`
}

// MessageLocation is where a backend has a message: in a backend channel, or,
// for private messages, with the user on the other end of the conversation.
// Exactly one is set.
type MessageLocation struct {
	ChannelID string
	UserID    string
}

// ErrMessageCopyExists is returned when adding a copy with a native ID that the
// backend already has a copy for.
var ErrMessageCopyExists = errors.New("message copy already exists")

// maxRecordAttempts is how many times to look for a message before giving up
// on it. Another writer recording the same message in between is the only
// reason to look twice.
const maxRecordAttempts = 2

// CreateMessage adds a message with no author and no copies, for one that is
// about to be sent.
func (d *DB) CreateMessage(ctx context.Context) (*Message, error) {
	return insertWithNewID[Message](ctx, d.inner, d.newID, messageIDPrefix,
		"INSERT INTO seabird_messages (id) VALUES (?) RETURNING *")
}

// RecordMessage returns the message a backend calls nativeID, creating it with
// a copy at loc the first time it is seen. An empty authorUserID keeps the
// author already known, and a known author is never replaced.
func (d *DB) RecordMessage(
	ctx context.Context, backendID string, loc MessageLocation, nativeID, authorUserID string,
) (*Message, error) {
	for attempt := 1; ; attempt++ {
		var message Message
		err := sqlscan.Get(ctx, d.inner, &message, `
			SELECT m.* FROM seabird_messages m
			JOIN seabird_message_copies c ON c.message_id = m.id
			WHERE c.backend_id = ? AND c.native_id = ?`,
			backendID, nativeID)
		if err == nil {
			return d.fillMessageAuthor(ctx, &message, authorUserID)
		}
		if !sqlscan.NotFound(err) {
			return nil, fmt.Errorf("look up message: %w", err)
		}

		created, err := d.insertMessage(ctx, backendID, loc, nativeID, authorUserID)
		if errors.Is(err, ErrMessageCopyExists) && attempt < maxRecordAttempts {
			continue
		}
		return created, err
	}
}

// insertMessage adds a message and its first copy together.
func (d *DB) insertMessage(
	ctx context.Context, backendID string, loc MessageLocation, nativeID, authorUserID string,
) (*Message, error) {
	tx, err := d.inner.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()

	message, err := insertWithNewID[Message](ctx, tx, d.newID, messageIDPrefix,
		"INSERT INTO seabird_messages (id, author_user_id) VALUES (?, nullif(?, '')) RETURNING *",
		authorUserID)
	if err != nil {
		return nil, err
	}
	if err := insertMessageCopy(ctx, tx, message.ID, backendID, loc, nativeID, 0); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return message, nil
}

// fillMessageAuthor sets the author of message if it has none and one is known.
func (d *DB) fillMessageAuthor(ctx context.Context, message *Message, authorUserID string) (*Message, error) {
	if authorUserID == "" || message.AuthorUserID != nil {
		return message, nil
	}
	_, err := d.inner.ExecContext(ctx,
		"UPDATE seabird_messages SET author_user_id = ? WHERE id = ? AND author_user_id IS NULL",
		authorUserID, message.ID)
	if err != nil {
		return nil, fmt.Errorf("set message author: %w", err)
	}
	message.AuthorUserID = &authorUserID
	return message, nil
}

// AddMessageCopy records that a backend has the message as nativeID at loc, as
// the given part. It returns ErrMessageCopyExists if the backend already has a
// copy with that native ID.
func (d *DB) AddMessageCopy(
	ctx context.Context, messageID, backendID string, loc MessageLocation, nativeID string, part int,
) error {
	return insertMessageCopy(ctx, d.inner, messageID, backendID, loc, nativeID, part)
}

// execer is what insertMessageCopy needs, which a database and a transaction
// both have.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// insertMessageCopy adds a message copy using q, which may be a transaction.
func insertMessageCopy(
	ctx context.Context, q execer, messageID, backendID string, loc MessageLocation, nativeID string, part int,
) error {
	_, err := q.ExecContext(ctx, `
		INSERT INTO seabird_message_copies (message_id, backend_id, channel_id, user_id, native_id, part)
		VALUES (?, ?, nullif(?, ''), nullif(?, ''), ?, ?)`,
		messageID, backendID, loc.ChannelID, loc.UserID, nativeID, part)
	if errors.Is(err, sqlite3.CONSTRAINT_UNIQUE) {
		return fmt.Errorf("%w: %q", ErrMessageCopyExists, nativeID)
	}
	if err != nil {
		return fmt.Errorf("insert message copy: %w", err)
	}
	return nil
}

// GetMessage returns the message with the given ID, or ErrNotFound.
func (d *DB) GetMessage(ctx context.Context, id string) (*Message, error) {
	return getByID[Message](ctx, d, "SELECT * FROM seabird_messages WHERE id = ?", id)
}

// FindMessageCopy returns the first part of the message's copy at loc on a
// backend, or ErrNotFound if the backend has none there.
func (d *DB) FindMessageCopy(
	ctx context.Context, messageID, backendID string, loc MessageLocation,
) (*MessageCopy, error) {
	// A copy always has a channel or a user, so an empty location has none.
	if loc == (MessageLocation{}) {
		return nil, ErrNotFound
	}

	var found MessageCopy
	err := sqlscan.Get(ctx, d.inner, &found, `
		SELECT * FROM seabird_message_copies
		WHERE message_id = ? AND backend_id = ?
			AND channel_id IS nullif(?, '') AND user_id IS nullif(?, '')
		ORDER BY part
		LIMIT 1`,
		messageID, backendID, loc.ChannelID, loc.UserID)
	if sqlscan.NotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query message copy: %w", err)
	}
	return &found, nil
}
