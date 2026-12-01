package core

import (
	"context"
	"errors"

	"github.com/belak/x/slogx"
	"github.com/seabird-chat/seabird-core/internal/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errMessageNotFound = status.Error(codes.NotFound, "message not found")

// messageRefs are the IDs plugins know a message by: its own, and the one of the
// message it replies to. Either can be empty.
type messageRefs struct {
	id        string
	replyToID string
}

// channelLocation is where a message in a backend channel is, or no location
// if there is no channel.
func channelLocation(channel *Channel) MessageLocation {
	if channel == nil {
		return MessageLocation{}
	}
	return MessageLocation{ChannelID: channel.ID}
}

// userLocation is where a private message with a user is. It is no location if
// the user has no ID.
func userLocation(user *pb.User) MessageLocation {
	return MessageLocation{UserID: user.GetId()}
}

// checkReplyTo checks that a plugin's request replies to a message core knows,
// if it replies to one.
func (s *Server) checkReplyTo(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	if err := checkID("reply_to_id", id, messageIDPrefix); err != nil {
		return err
	}
	_, err := s.DB.GetMessage(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return errMessageNotFound
	}
	return err
}

// newMessageRefs creates the message a plugin's request is about to send, which
// replies to replyToID if it's set.
func (s *Server) newMessageRefs(ctx context.Context, replyToID string) (messageRefs, error) {
	message, err := s.DB.CreateMessage(ctx)
	if err != nil {
		return messageRefs{}, err
	}
	return messageRefs{id: message.ID, replyToID: replyToID}, nil
}

// replyTarget returns what b is told to reply to at loc, or nil if the message
// doesn't reply to anything or b can't reply. The target has no message ID if b
// has no copy of the message there.
func (s *Server) replyTarget(
	ctx context.Context, b *backend, replyToID string, loc MessageLocation,
) (*pb.ReplyTarget, error) {
	if replyToID == "" || !b.features[pb.BackendFeature_BACKEND_FEATURE_REPLY] {
		return nil, nil
	}

	message, err := s.DB.GetMessage(ctx, replyToID)
	if err != nil {
		return nil, err
	}
	target := &pb.ReplyTarget{}

	found, err := s.DB.FindMessageCopy(ctx, replyToID, b.row.ID, loc)
	if err == nil {
		target.MessageId = found.NativeID
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	author, err := s.messageAuthor(ctx, message)
	if err != nil {
		return nil, err
	}
	if author != nil {
		// Backends never see seabird IDs.
		target.Author = &pb.User{DisplayName: author.GetDisplayName()}
	}
	return target, nil
}

// messageAuthor returns the author of a message as plugins see them, or nil if
// it isn't known.
func (s *Server) messageAuthor(ctx context.Context, message *Message) (*pb.User, error) {
	if message.AuthorUserID == nil {
		return nil, nil
	}
	user, err := s.DB.GetUser(ctx, *message.AuthorUserID)
	if err != nil {
		return nil, err
	}
	return &pb.User{Id: user.ID, DisplayName: user.DisplayName}, nil
}

// recordSent records the IDs a backend gave a message core sent it as copies of
// the message at loc, in the order they were sent. The message has already been
// sent, so a failure to record it is logged and the send still succeeds.
func (s *Server) recordSent(
	ctx context.Context, messageID, backendID string, loc MessageLocation, nativeIDs []string,
) {
	if messageID == "" {
		return
	}

	logger := slogx.FromContext(ctx)
	for part, nativeID := range nativeIDs {
		if nativeID == "" {
			continue
		}
		err := s.DB.AddMessageCopy(ctx, messageID, backendID, loc, nativeID, part)
		if err != nil {
			logger.WarnContext(ctx, "failed to record sent message",
				slogx.String("message_id", messageID), slogx.String("backend_id", backendID), slogx.Err(err))
		}
	}
}

// resolveMessage returns the IDs plugins use for a message a backend reported
// and the message it replies to, recording them if they're new. author is the
// message's author, as resolveUser returns them. Either ID is empty if the
// backend didn't give one, and so is the reply if loc is empty, since there is
// nowhere to record it.
func (s *Server) resolveMessage(
	ctx context.Context, b *backend, loc MessageLocation, author *pb.User, id string, replyTo *pb.MessageRef,
) (string, *pb.MessageRef, error) {
	if loc == (MessageLocation{}) {
		return "", nil, nil
	}

	var messageID string
	if id != "" {
		message, err := s.DB.RecordMessage(ctx, b.row.ID, loc, id, author.GetId())
		if err != nil {
			return "", nil, err
		}
		messageID = message.ID
	}

	ref, err := s.resolveMessageRef(ctx, b, loc, replyTo)
	if err != nil {
		return "", nil, err
	}
	return messageID, ref, nil
}

// resolveMessageRef returns a reference to another message from a backend with
// the IDs plugins use. The author is the one the backend gave, or else the one
// core knows.
func (s *Server) resolveMessageRef(
	ctx context.Context, b *backend, loc MessageLocation, ref *pb.MessageRef,
) (*pb.MessageRef, error) {
	if ref.GetId() == "" {
		return nil, nil
	}

	author, err := s.resolveUser(ctx, b, ref.GetAuthor())
	if err != nil {
		return nil, err
	}
	message, err := s.DB.RecordMessage(ctx, b.row.ID, loc, ref.GetId(), author.GetId())
	if err != nil {
		return nil, err
	}

	if author.GetId() == "" {
		known, err := s.messageAuthor(ctx, message)
		if err != nil {
			return nil, err
		}
		if known != nil {
			author = known
		}
	}
	if author.GetId() == "" && author.GetDisplayName() == "" {
		author = nil
	}
	return &pb.MessageRef{Id: message.ID, Author: author}, nil
}
