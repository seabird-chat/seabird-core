package core

import (
	"cmp"
	"context"
	"fmt"

	"github.com/belak/x/slogx"
	"github.com/seabird-chat/seabird-core/internal/pb"
	"google.golang.org/protobuf/proto"
)

// Backends don't say how they recognize commands and mentions, so relays
// assume the usual command prefix and bot name.
const (
	commandPrefix = "!"
	mentionPrefix = "seabird: "
)

// relayQueueSize is how many relays can wait to be sent to a backend. They're
// queued while handling another backend's events, which can't wait, so a relay
// that finds the queue full is dropped.
const relayQueueSize = 32

// relay is chat from one member of a group, on its way to another.
type relay struct {
	channelID string // the member it's for
	messageID string // the message being relayed, empty if it has no ID
	request   *pb.ChatRequest
}

// chatContent is chat a backend reported, ready to relay.
type chatContent struct {
	author *pb.User
	action bool
	body   *pb.Block // normalized; shared with the published event
	tags   map[string]string

	// message is the message's ID and the one it replies to, as plugins know
	// them.
	message messageRefs
}

// relayChat copies chat from a channel to the other members of its group, if
// it's in one. Members on disconnected backends are skipped.
func (s *Server) relayChat(ctx context.Context, from *backend, channel *Channel, content chatContent) error {
	if channel == nil || channel.GroupID == nil {
		return nil
	}

	members, err := s.DB.ListGroupMembers(ctx, *channel.GroupID)
	if err != nil {
		return err
	}
	for _, member := range members {
		if member.ID == channel.ID {
			continue
		}
		target := s.backends.get(member.BackendID)
		if target == nil {
			s.countRelay(member.ID, resultOffline)
			continue
		}
		// A reply that can't be resolved is relayed as an ordinary message, so it
		// doesn't stop the rest of the group from getting it.
		reply, err := s.replyTarget(ctx, target, content.message.replyToID, MessageLocation{ChannelID: member.ID})
		if err != nil {
			slogx.FromContext(ctx).WarnContext(ctx, "failed to resolve reply for channel group member",
				slogx.String("channel_id", member.ID), slogx.Err(err))
			reply = nil
		}
		s.queueRelay(ctx, target, relay{
			channelID: member.ID,
			messageID: content.message.id,
			request:   relayRequest(target, member, from.row, content, reply),
		})
	}
	return nil
}

// relayRequest is what target is asked to send to member. Backends that show
// authors themselves are told who it's from, and the rest get the author in
// the message, with their backend's display name or, failing that, its type.
// reply is what the relay replies to, if anything.
func relayRequest(
	target *backend, member Channel, from *Backend, content chatContent, reply *pb.ReplyTarget,
) *pb.ChatRequest {
	if target.features[pb.BackendFeature_BACKEND_FEATURE_AUTHOR] {
		// Backends never see seabird IDs, so only what describes the author
		// is passed on.
		author := &pb.User{DisplayName: content.author.GetDisplayName()}
		authorBackend := &pb.Backend{Type: from.Type, DisplayName: from.DisplayName}

		if content.action {
			return &pb.ChatRequest{Inner: &pb.ChatRequest_PerformAction{PerformAction: &pb.PerformActionChatRequest{
				ChannelId:     member.ExternalID,
				Text:          content.body.GetPlain(),
				RootBlock:     content.body,
				Tags:          content.tags,
				Author:        author,
				AuthorBackend: authorBackend,
				ReplyTo:       reply,
			}}}
		}
		return &pb.ChatRequest{Inner: &pb.ChatRequest_SendMessage{SendMessage: &pb.SendMessageChatRequest{
			ChannelId:     member.ExternalID,
			Text:          content.body.GetPlain(),
			RootBlock:     content.body,
			Tags:          content.tags,
			Author:        author,
			AuthorBackend: authorBackend,
			ReplyTo:       reply,
		}}}
	}

	block := withAuthor(content, cmp.Or(from.DisplayName, from.Type))
	return &pb.ChatRequest{Inner: &pb.ChatRequest_SendMessage{SendMessage: &pb.SendMessageChatRequest{
		ChannelId: member.ExternalID,
		Text:      block.GetPlain(),
		RootBlock: block,
		Tags:      content.tags,
		ReplyTo:   reply,
	}}}
}

// withAuthor puts the author ahead of content's body, as "alice (IRC): hi", or
// "* alice (IRC) waves" for actions, with the author in bold. backendName is
// what the author's backend is called.
func withAuthor(content chatContent, backendName string) *pb.Block {
	lead, tail := "", ": "
	if content.action {
		lead, tail = "* ", " "
	}
	label := fmt.Sprintf("%s (%s)", content.author.GetDisplayName(), backendName)

	// The body is shared with the published event, so it's copied before
	// its plain text is rendered again.
	var parts []*pb.Block
	if lead != "" {
		parts = append(parts, textBlock(lead))
	}
	parts = append(parts,
		&pb.Block{Inner: &pb.Block_Bold{Bold: &pb.BoldBlock{Inner: textBlock(label)}}},
		textBlock(tail),
		proto.Clone(content.body).(*pb.Block),
	)
	block := &pb.Block{Inner: &pb.Block_Container{Container: &pb.ContainerBlock{Inner: parts}}}

	// Every part is valid, so this can't fail.
	block, _ = normalizeBlock("", block)
	return block
}

// mentionBody is a mention as it was typed, assuming the bot's name.
func mentionBody(block *pb.Block) *pb.Block {
	body := &pb.Block{Inner: &pb.Block_Container{Container: &pb.ContainerBlock{
		Inner: []*pb.Block{textBlock(mentionPrefix), proto.Clone(block).(*pb.Block)},
	}}}

	// The mention was already normalized, so this can't fail.
	body, _ = normalizeBlock("", body)
	return body
}

// commandBody is a command as it was typed, assuming the command prefix.
func commandBody(command *pb.CommandEvent) *pb.Block {
	text := commandPrefix + command.GetCommand()
	if command.GetArg() != "" {
		text += " " + command.GetArg()
	}
	body, _ := normalizeBlock(text, nil)
	return body
}

func textBlock(text string) *pb.Block {
	return &pb.Block{Inner: &pb.Block_Text{Text: &pb.TextBlock{Text: text}}}
}

// queueRelay hands r to target's relay worker, dropping it if the queue is
// full.
func (s *Server) queueRelay(ctx context.Context, target *backend, r relay) {
	select {
	case target.relays <- r:
	default:
		s.countRelay(r.channelID, resultDropped)
		slogx.FromContext(ctx).WarnContext(ctx, "relay queue full, dropping relay",
			slogx.String("channel_id", r.channelID))
	}
}

// runRelays sends b the relays queued for it, one at a time so they arrive in
// order, until ctx is done.
func (s *Server) runRelays(ctx context.Context, b *backend) {
	logger := slogx.FromContext(ctx)
	for {
		select {
		case r := <-b.relays:
			// Both cases can be ready, and it's too late to send anything.
			if ctx.Err() != nil {
				s.countRelay(r.channelID, resultOffline)
				return
			}

			reply, err := s.issueRequest(ctx, b, r.request)
			if err == nil && reply.GetSuccess() == nil {
				err = replyError(reply)
			}
			s.countRelay(r.channelID, deliveryResult(err))
			if err != nil {
				logger.WarnContext(ctx, "failed to relay to channel group member",
					slogx.String("channel_id", r.channelID), slogx.Err(err))
				continue
			}
			s.recordSent(ctx, r.messageID, b.row.ID, MessageLocation{ChannelID: r.channelID}, reply.GetSuccess().GetMessageIds())
		case <-ctx.Done():
			return
		}
	}
}

// abandonRelays empties b's relay queue once runRelays has stopped, counting
// what was never sent.
func (s *Server) abandonRelays(b *backend) {
	for {
		select {
		case r := <-b.relays:
			s.countRelay(r.channelID, resultOffline)
		default:
			return
		}
	}
}

func (s *Server) countRelay(channelID, result string) {
	s.metrics().channelMessages.WithLabelValues(channelID, directionRelayed, result).Inc()
}
