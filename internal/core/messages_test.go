package core

import (
	"context"
	"testing"

	"github.com/alecthomas/assert/v2"
	"github.com/seabird-chat/seabird-core/internal/pb"
	"google.golang.org/grpc/codes"
)

var replyFeature = []pb.BackendFeature{pb.BackendFeature_BACKEND_FEATURE_REPLY}

// countMessageCopies returns how many copies of a message are recorded. Only
// tests waiting for relays use it: they are recorded in the background, and
// nothing at the boundary says when that is done.
func (e *testEnv) countMessageCopies(t *testing.T, messageID string) int {
	t.Helper()

	var n int
	err := e.server.DB.inner.QueryRowContext(context.Background(),
		"SELECT count(*) FROM seabird_message_copies WHERE message_id = ?", messageID).Scan(&n)
	assert.NoError(t, err)
	return n
}

// successWithIDs is a Success reply that gives the message the IDs its chat
// service made for it.
func successWithIDs(ids ...string) *pb.ChatEvent {
	return &pb.ChatEvent{Inner: &pb.ChatEvent_Success{Success: &pb.SuccessChatEvent{MessageIds: ids}}}
}

// publishedMessage returns the ID and reply of a chat event plugins were sent.
func publishedMessage(t *testing.T, event *pb.Event) (string, *pb.MessageRef) {
	t.Helper()

	switch inner := event.GetInner().(type) {
	case *pb.Event_Message:
		return inner.Message.GetId(), inner.Message.GetReplyTo()
	case *pb.Event_Mention:
		return inner.Mention.GetId(), inner.Mention.GetReplyTo()
	case *pb.Event_Action:
		return inner.Action.GetId(), inner.Action.GetReplyTo()
	case *pb.Event_Command:
		return inner.Command.GetId(), inner.Command.GetReplyTo()
	case *pb.Event_PrivateMessage:
		return inner.PrivateMessage.GetId(), inner.PrivateMessage.GetReplyTo()
	case *pb.Event_PrivateAction:
		return inner.PrivateAction.GetId(), inner.PrivateAction.GetReplyTo()
	}
	t.Fatalf("not a chat event: %v", event)
	return "", nil
}

// chatKind builds one of the kinds of chat a backend reports, from alice in the
// channel, with the given message ID and reply.
type chatKind struct {
	name  string
	build func(channel, id string, replyTo *pb.MessageRef) *pb.ChatEvent
}

var channelChatKinds = []chatKind{
	{"message", func(channel, id string, replyTo *pb.MessageRef) *pb.ChatEvent {
		return &pb.ChatEvent{Inner: &pb.ChatEvent_Message{Message: &pb.MessageEvent{
			Source: chatSource(channel, "alice", "Alice"), Text: "hi", Id: id, ReplyTo: replyTo,
		}}}
	}},
	{"mention", func(channel, id string, replyTo *pb.MessageRef) *pb.ChatEvent {
		return &pb.ChatEvent{Inner: &pb.ChatEvent_Mention{Mention: &pb.MentionEvent{
			Source: chatSource(channel, "alice", "Alice"), Text: "hi", Id: id, ReplyTo: replyTo,
		}}}
	}},
	{"action", func(channel, id string, replyTo *pb.MessageRef) *pb.ChatEvent {
		return &pb.ChatEvent{Inner: &pb.ChatEvent_Action{Action: &pb.ActionEvent{
			Source: chatSource(channel, "alice", "Alice"), Text: "waves", Id: id, ReplyTo: replyTo,
		}}}
	}},
	{"command", func(channel, id string, replyTo *pb.MessageRef) *pb.ChatEvent {
		return &pb.ChatEvent{Inner: &pb.ChatEvent_Command{Command: &pb.CommandEvent{
			Source: chatSource(channel, "alice", "Alice"), Command: "help", Id: id, ReplyTo: replyTo,
		}}}
	}},
}

var privateChatKinds = []chatKind{
	{"private message", func(_, id string, replyTo *pb.MessageRef) *pb.ChatEvent {
		return &pb.ChatEvent{Inner: &pb.ChatEvent_PrivateMessage{PrivateMessage: &pb.PrivateMessageEvent{
			Source: &pb.User{Id: "alice", DisplayName: "Alice"}, Text: "psst", Id: id, ReplyTo: replyTo,
		}}}
	}},
	{"private action", func(_, id string, replyTo *pb.MessageRef) *pb.ChatEvent {
		return &pb.ChatEvent{Inner: &pb.ChatEvent_PrivateAction{PrivateAction: &pb.PrivateActionEvent{
			Source: &pb.User{Id: "alice", DisplayName: "Alice"}, Text: "waves", Id: id, ReplyTo: replyTo,
		}}}
	}},
}

func TestIngestEventsTranslateMessageIDs(t *testing.T) {
	t.Parallel()

	type testCase struct {
		kind chatKind
		rpc  replyRPC
	}
	var cases []testCase
	for _, kind := range channelChatKinds {
		cases = append(cases, testCase{kind, replyRPCs[0]})
	}
	for _, kind := range privateChatKinds {
		cases = append(cases, testCase{kind, replyRPCs[2]})
	}

	for _, tt := range cases {
		t.Run(tt.kind.name, func(t *testing.T) {
			t.Parallel()

			env := startTestEnvWithFeatures(t, replyFeature)
			replyTo := &pb.MessageRef{Id: "m1", Author: &pb.User{Id: "bob", DisplayName: "Bob"}}
			env.backend.send(tt.kind.build(testChannelPath, "m2", replyTo))

			// Plugins get seabird IDs, for the message, the one it replies to, and
			// that one's author.
			id, ref := publishedMessage(t, env.events.next(t))
			assertSeabirdID(t, messageIDPrefix, id)
			assertSeabirdID(t, messageIDPrefix, ref.GetId())
			assert.NotEqual(t, id, ref.GetId())
			bobID := env.userIDFor(t, env.backendID, "bob")
			assertProtoEqual(t, &pb.User{Id: bobID, DisplayName: "Bob"}, ref.GetAuthor())

			// And replying to either gets the backend's own IDs back.
			target := tt.rpc.target(t, env)
			assertProtoEqual(t, &pb.ReplyTarget{MessageId: "m2", Author: &pb.User{DisplayName: "Alice"}},
				tt.rpc.replyTargetFor(t, env, target, id))
			assertProtoEqual(t, &pb.ReplyTarget{MessageId: "m1", Author: &pb.User{DisplayName: "Bob"}},
				tt.rpc.replyTargetFor(t, env, target, ref.GetId()))
		})
	}
}

func TestIngestEventsMessageIDsAreStable(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)

	// The same native ID is the same message, however it comes up.
	env.backend.send(channelChatKinds[0].build(testChannelPath, "m1", nil))
	first, _ := publishedMessage(t, env.events.next(t))
	env.backend.send(channelChatKinds[0].build(testChannelPath, "m1", nil))
	again, _ := publishedMessage(t, env.events.next(t))
	assert.Equal(t, first, again)

	// A reply to a message is a reply to the ID it had when it was reported.
	env.backend.send(channelChatKinds[1].build(testChannelPath, "m2", &pb.MessageRef{Id: "m1"}))
	_, ref := publishedMessage(t, env.events.next(t))
	assert.Equal(t, first, ref.GetId())

	// A message can be seen first as a reply, and keeps its ID once it's reported.
	env.backend.send(channelChatKinds[0].build(testChannelPath, "m3", &pb.MessageRef{Id: "m0"}))
	_, ref = publishedMessage(t, env.events.next(t))
	env.backend.send(channelChatKinds[0].build(testChannelPath, "m0", nil))
	earlier, _ := publishedMessage(t, env.events.next(t))
	assert.Equal(t, ref.GetId(), earlier)

	// Different messages have different IDs.
	assert.NotEqual(t, first, earlier)
	assert.NotEqual(t, first, ref.GetId())
}

func TestIngestEventsWithoutIDsHaveNone(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	for _, kind := range append(append([]chatKind{}, channelChatKinds...), privateChatKinds...) {
		env.backend.send(kind.build(testChannelPath, "", nil))

		id, ref := publishedMessage(t, env.events.next(t))
		assert.Equal(t, "", id, kind.name)
		assert.Zero(t, ref, kind.name)
	}

	// A reply still has its ID when the message replying doesn't.
	env.backend.send(channelChatKinds[0].build(testChannelPath, "", &pb.MessageRef{Id: "m1"}))
	id, ref := publishedMessage(t, env.events.next(t))
	assert.Equal(t, "", id)
	assertSeabirdID(t, messageIDPrefix, ref.GetId())
}

func TestIngestEventsKnowReplyAuthors(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	send := func(id string, replyTo *pb.MessageRef) *pb.MessageRef {
		t.Helper()

		env.backend.send(channelChatKinds[0].build(testChannelPath, id, replyTo))
		_, ref := publishedMessage(t, env.events.next(t))
		return ref
	}

	// A message's author is known from when it was reported.
	send("m1", nil)
	aliceID := env.userIDFor(t, env.backendID, "alice")
	ref := send("m2", &pb.MessageRef{Id: "m1"})
	assertProtoEqual(t, &pb.User{Id: aliceID, DisplayName: "Alice"}, ref.GetAuthor())

	// A reply can bring the author of a message that wasn't seen, and it's
	// remembered for later replies.
	ref = send("m3", &pb.MessageRef{Id: "m0", Author: &pb.User{Id: "bob", DisplayName: "Bob"}})
	bobID := env.userIDFor(t, env.backendID, "bob")
	assertProtoEqual(t, &pb.User{Id: bobID, DisplayName: "Bob"}, ref.GetAuthor())
	ref = send("m4", &pb.MessageRef{Id: "m0"})
	assertProtoEqual(t, &pb.User{Id: bobID, DisplayName: "Bob"}, ref.GetAuthor())

	// Otherwise there is no author.
	ref = send("m5", &pb.MessageRef{Id: "m9"})
	assert.Zero(t, ref.GetAuthor())
	assertSeabirdID(t, messageIDPrefix, ref.GetId())

	// An author learned later is filled in.
	ref = send("m6", &pb.MessageRef{Id: "m9", Author: &pb.User{Id: "alice", DisplayName: "Alice"}})
	assertProtoEqual(t, &pb.User{Id: aliceID, DisplayName: "Alice"}, ref.GetAuthor())
	ref = send("m7", &pb.MessageRef{Id: "m9"})
	assertProtoEqual(t, &pb.User{Id: aliceID, DisplayName: "Alice"}, ref.GetAuthor())
}

func TestIngestEventsKeepMessagesInTheirChannels(t *testing.T) {
	t.Parallel()

	env := startTestEnvWithFeatures(t, replyFeature)
	other := "#other"
	env.backend.send(joinEvent(other, other, ""))
	channel, private := replyRPCs[0], replyRPCs[2]

	// A reply's message is in the channel of the message that replies to it.
	env.backend.send(channelChatKinds[0].build(other, "m2", &pb.MessageRef{Id: "m1"}))
	_, ref := publishedMessage(t, env.events.next(t))
	otherID := env.waitForChannel(t, env.backendID, other)
	assert.Equal(t, "m1", channel.replyTargetFor(t, env, otherID, ref.GetId()).GetMessageId())
	assert.Equal(t, "", channel.replyTargetFor(t, env, env.channelID, ref.GetId()).GetMessageId())

	// Private messages are with the user.
	env.backend.send(privateChatKinds[0].build("", "m3", &pb.MessageRef{Id: "m4"}))
	_, ref = publishedMessage(t, env.events.next(t))
	alice := aliceTarget(t, env)
	assert.Equal(t, "m4", private.replyTargetFor(t, env, alice, ref.GetId()).GetMessageId())
	assert.Equal(t, "", channel.replyTargetFor(t, env, env.channelID, ref.GetId()).GetMessageId())
}

// replyRPC is one of the four RPCs that send chat, as used to reply to a
// message.
type replyRPC struct {
	name string

	// chat is what the backend reports for a message from alice where the RPC
	// sends to.
	chat func(id string, replyTo *pb.MessageRef) *pb.ChatEvent

	// target is the ID the RPC sends to.
	target func(t *testing.T, e *testEnv) string

	// call makes the request, returning the new message's ID.
	call func(ctx context.Context, e *testEnv, target, replyToID string) (string, error)

	// request and event pull the reply out of what the backend and the plugins
	// receive. They report false for the wrong kind of message.
	request func(*pb.ChatRequest) (*pb.ReplyTarget, bool)
	event   func(*pb.Event) (messageID, replyToID string, ok bool)
}

func aliceTarget(t *testing.T, e *testEnv) string { return e.userIDFor(t, e.backendID, "alice") }

var replyRPCs = []replyRPC{
	{
		name: "SendMessage",
		chat: func(id string, replyTo *pb.MessageRef) *pb.ChatEvent {
			return channelChatKinds[0].build(testChannelPath, id, replyTo)
		},
		target: func(t *testing.T, e *testEnv) string { return e.channelID },
		call: func(ctx context.Context, e *testEnv, target, replyToID string) (string, error) {
			resp, err := e.plugin.SendMessage(ctx, &pb.SendMessageRequest{ChannelId: target, Text: "hi", ReplyToId: replyToID})
			return resp.GetMessageId(), err
		},
		request: func(r *pb.ChatRequest) (*pb.ReplyTarget, bool) {
			m := r.GetSendMessage()
			return m.GetReplyTo(), m != nil
		},
		event: func(e *pb.Event) (string, string, bool) {
			m := e.GetSendMessage()
			return m.GetMessageId(), m.GetReplyToId(), m != nil
		},
	},
	{
		name: "PerformAction",
		chat: func(id string, replyTo *pb.MessageRef) *pb.ChatEvent {
			return channelChatKinds[0].build(testChannelPath, id, replyTo)
		},
		target: func(t *testing.T, e *testEnv) string { return e.channelID },
		call: func(ctx context.Context, e *testEnv, target, replyToID string) (string, error) {
			resp, err := e.plugin.PerformAction(ctx, &pb.PerformActionRequest{ChannelId: target, Text: "waves", ReplyToId: replyToID})
			return resp.GetMessageId(), err
		},
		request: func(r *pb.ChatRequest) (*pb.ReplyTarget, bool) {
			m := r.GetPerformAction()
			return m.GetReplyTo(), m != nil
		},
		event: func(e *pb.Event) (string, string, bool) {
			m := e.GetPerformAction()
			return m.GetMessageId(), m.GetReplyToId(), m != nil
		},
	},
	{
		name: "SendPrivateMessage",
		chat: func(id string, replyTo *pb.MessageRef) *pb.ChatEvent {
			return privateChatKinds[0].build("", id, replyTo)
		},
		target: aliceTarget,
		call: func(ctx context.Context, e *testEnv, target, replyToID string) (string, error) {
			resp, err := e.plugin.SendPrivateMessage(ctx, &pb.SendPrivateMessageRequest{UserId: target, Text: "hi", ReplyToId: replyToID})
			return resp.GetMessageId(), err
		},
		request: func(r *pb.ChatRequest) (*pb.ReplyTarget, bool) {
			m := r.GetSendPrivateMessage()
			return m.GetReplyTo(), m != nil
		},
		event: func(e *pb.Event) (string, string, bool) {
			m := e.GetSendPrivateMessage()
			return m.GetMessageId(), m.GetReplyToId(), m != nil
		},
	},
	{
		name: "PerformPrivateAction",
		chat: func(id string, replyTo *pb.MessageRef) *pb.ChatEvent {
			return privateChatKinds[0].build("", id, replyTo)
		},
		target: aliceTarget,
		call: func(ctx context.Context, e *testEnv, target, replyToID string) (string, error) {
			resp, err := e.plugin.PerformPrivateAction(ctx, &pb.PerformPrivateActionRequest{UserId: target, Text: "waves", ReplyToId: replyToID})
			return resp.GetMessageId(), err
		},
		request: func(r *pb.ChatRequest) (*pb.ReplyTarget, bool) {
			m := r.GetPerformPrivateAction()
			return m.GetReplyTo(), m != nil
		},
		event: func(e *pb.Event) (string, string, bool) {
			m := e.GetPerformPrivateAction()
			return m.GetMessageId(), m.GetReplyToId(), m != nil
		},
	},
}

// reportMessage has the backend report a message from alice, and returns the
// ID plugins see for it.
func (r replyRPC) reportMessage(t *testing.T, e *testEnv, id string) string {
	t.Helper()

	e.backend.send(r.chat(id, nil))
	messageID, _ := publishedMessage(t, e.events.next(t))
	return messageID
}

// replyTargetFor has the plugin reply to a message through r, answers the
// backend's request, and returns what the backend was told to reply to.
func (r replyRPC) replyTargetFor(t *testing.T, e *testEnv, target, messageID string) *pb.ReplyTarget {
	t.Helper()

	result := runAsync(func() (string, error) { return r.call(e.ctx, e, target, messageID) })
	request, err := e.backend.recv()
	assert.NoError(t, err)
	replyTo, ok := r.request(request)
	assert.True(t, ok, "wrong kind of request")
	e.backend.reply(request, successEvent(""))
	assert.NoError(t, waitFor(t, result, "result").err)
	e.events.next(t)
	return replyTo
}

func TestSendRPCsReply(t *testing.T) {
	t.Parallel()

	for _, rpc := range replyRPCs {
		t.Run(rpc.name, func(t *testing.T) {
			t.Parallel()

			env := startTestEnvWithFeatures(t, replyFeature)
			original := rpc.reportMessage(t, env, "m1")
			target := rpc.target(t, env)

			result := runAsync(func() (string, error) { return rpc.call(env.ctx, env, target, original) })

			// The backend is told which message to reply to, by its own ID, and who
			// wrote it, without a seabird ID.
			request, err := env.backend.recv()
			assert.NoError(t, err)
			replyTo, ok := rpc.request(request)
			assert.True(t, ok, "wrong kind of request")
			assertProtoEqual(t, &pb.ReplyTarget{MessageId: "m1", Author: &pb.User{DisplayName: "Alice"}}, replyTo)
			env.backend.reply(request, successWithIDs("s1", "s2"))

			// Plugins are told the new message's ID, and the same one is in the event.
			got := waitFor(t, result, "result")
			assert.NoError(t, got.err)
			assertSeabirdID(t, messageIDPrefix, got.value)
			assert.NotEqual(t, original, got.value)
			messageID, replyToID, ok := rpc.event(env.events.next(t))
			assert.True(t, ok, "wrong kind of event")
			assert.Equal(t, got.value, messageID)
			assert.Equal(t, original, replyToID)

			// Whichever part of it is replied to, it's the message that was sent.
			for i, nativeID := range []string{"s1", "s2"} {
				env.backend.send(rpc.chat("r"+nativeID, &pb.MessageRef{Id: nativeID}))
				_, ref := publishedMessage(t, env.events.next(t))
				assert.Equal(t, got.value, ref.GetId(), "reply %d", i)
			}

			// Replies to what was sent go to the first part.
			assert.Equal(t, "s1", rpc.replyTargetFor(t, env, target, got.value).GetMessageId())
		})
	}
}

func TestSendRPCsReplyOnBackendsThatCannot(t *testing.T) {
	t.Parallel()

	for _, rpc := range replyRPCs {
		t.Run(rpc.name, func(t *testing.T) {
			t.Parallel()

			env := startTestEnv(t)
			original := rpc.reportMessage(t, env, "m1")

			result := runAsync(func() (string, error) { return rpc.call(env.ctx, env, rpc.target(t, env), original) })

			// It's sent as an ordinary message, but plugins are still told what it
			// replies to, and the IDs the backend gives it are still known.
			request, err := env.backend.recv()
			assert.NoError(t, err)
			replyTo, ok := rpc.request(request)
			assert.True(t, ok, "wrong kind of request")
			assert.Zero(t, replyTo)
			env.backend.reply(request, successWithIDs("s1"))
			got := waitFor(t, result, "result")
			assert.NoError(t, got.err)

			_, replyToID, _ := rpc.event(env.events.next(t))
			assert.Equal(t, original, replyToID)
			env.backend.send(rpc.chat("r1", &pb.MessageRef{Id: "s1"}))
			_, ref := publishedMessage(t, env.events.next(t))
			assert.Equal(t, got.value, ref.GetId())
		})
	}
}

func TestSendRPCsWithoutRepliesAreNotReplies(t *testing.T) {
	t.Parallel()

	for _, rpc := range replyRPCs {
		t.Run(rpc.name, func(t *testing.T) {
			t.Parallel()

			env := startTestEnvWithFeatures(t, replyFeature)
			rpc.reportMessage(t, env, "m1")

			result := runAsync(func() (string, error) { return rpc.call(env.ctx, env, rpc.target(t, env), "") })

			request, err := env.backend.recv()
			assert.NoError(t, err)
			replyTo, _ := rpc.request(request)
			assert.Zero(t, replyTo)
			// A backend that doesn't know the IDs of what it sends isn't an error.
			env.backend.reply(request, successEvent(""))

			got := waitFor(t, result, "result")
			assert.NoError(t, got.err)
			assertSeabirdID(t, messageIDPrefix, got.value)
			messageID, replyToID, _ := rpc.event(env.events.next(t))
			assert.Equal(t, got.value, messageID)
			assert.Equal(t, "", replyToID)

			// With no IDs from the backend there is nothing to reply to natively.
			assertProtoEqual(t, &pb.ReplyTarget{}, rpc.replyTargetFor(t, env, rpc.target(t, env), got.value))
		})
	}
}

func TestSendRPCsRejectBadReplyIDs(t *testing.T) {
	t.Parallel()

	for _, rpc := range replyRPCs {
		t.Run(rpc.name, func(t *testing.T) {
			t.Parallel()

			env := startTestEnvWithFeatures(t, replyFeature)
			rpc.reportMessage(t, env, "m1")
			target := rpc.target(t, env)

			// Only the right kind of ID names a message, and it has to be one core knows.
			_, err := rpc.call(env.ctx, env, target, target)
			assertStatus(t, err, codes.InvalidArgument,
				"invalid reply_to_id: \""+target+"\" isn't a message ID")
			_, err = rpc.call(env.ctx, env, target, "sbm_nowhere")
			assertStatus(t, err, codes.NotFound, "message not found")

			// Neither is announced or sent.
			env.assertNothingPublished(t)
		})
	}
}

func TestSendRPCsGiveMessageIDsWhenSendingFails(t *testing.T) {
	t.Parallel()

	env := startTestEnvWithFeatures(t, replyFeature)
	rpc := replyRPCs[0]
	original := rpc.reportMessage(t, env, "m1")

	result := runAsync(func() (string, error) { return rpc.call(env.ctx, env, rpc.target(t, env), original) })
	request, err := env.backend.recv()
	assert.NoError(t, err)
	env.backend.reply(request, &pb.ChatEvent{Inner: &pb.ChatEvent_Failed{Failed: &pb.FailedChatEvent{Reason: "nope"}}})
	assertStatus(t, waitFor(t, result, "result").err, codes.Unknown, "nope")

	// The event has the new message's ID even though nothing was sent.
	messageID, replyToID, _ := rpc.event(env.events.next(t))
	assertSeabirdID(t, messageIDPrefix, messageID)
	assert.Equal(t, original, replyToID)

	// Nothing was sent, so there is nothing to reply to natively.
	assertProtoEqual(t, &pb.ReplyTarget{}, rpc.replyTargetFor(t, env, rpc.target(t, env), messageID))
}

func TestSendRPCsIgnoreIDsThatAreTaken(t *testing.T) {
	t.Parallel()

	env := startTestEnvWithFeatures(t, replyFeature)
	rpc := replyRPCs[0]
	original := rpc.reportMessage(t, env, "m1")

	// A backend that echoes what it sends can report it before it replies, and
	// then the message already has an ID.
	result := runAsync(func() (string, error) { return rpc.call(env.ctx, env, rpc.target(t, env), "") })
	request, err := env.backend.recv()
	assert.NoError(t, err)
	env.backend.reply(request, successWithIDs("m1", "s1"))

	got := waitFor(t, result, "result")
	assert.NoError(t, got.err)
	env.events.next(t)

	// The taken ID is still the message it was, and the new one is the sent
	// message's.
	assert.Equal(t, "s1", rpc.replyTargetFor(t, env, rpc.target(t, env), got.value).GetMessageId())
	assert.Equal(t, "m1", rpc.replyTargetFor(t, env, rpc.target(t, env), original).GetMessageId())
}

func TestSendPrivateRepliesStayInTheConversation(t *testing.T) {
	t.Parallel()

	env := startTestEnvWithFeatures(t, replyFeature)

	// A message in a channel isn't in the conversation with its author.
	original := replyRPCs[0].reportMessage(t, env, "m1")
	rpc := replyRPCs[2]
	env.backend.send(rpc.chat("p1", nil))
	private, _ := publishedMessage(t, env.events.next(t))

	for _, tt := range []struct {
		name, replyTo, wantID string
	}{
		{"message in a channel", original, ""},
		{"private message", private, "p1"},
	} {
		result := runAsync(func() (string, error) { return rpc.call(env.ctx, env, rpc.target(t, env), tt.replyTo) })
		request, err := env.backend.recv()
		assert.NoError(t, err)
		replyTo, _ := rpc.request(request)
		assertProtoEqual(t, &pb.ReplyTarget{MessageId: tt.wantID, Author: &pb.User{DisplayName: "Alice"}}, replyTo)
		env.backend.reply(request, successEvent(""))
		assert.NoError(t, waitFor(t, result, "result").err)
		env.events.next(t)
	}
}

func TestSendMessageRepliesToGroupMembersByTheirCopies(t *testing.T) {
	t.Parallel()

	both := []pb.BackendFeature{pb.BackendFeature_BACKEND_FEATURE_REPLY}
	tests := []struct {
		name            string
		discordFeatures []pb.BackendFeature
		wantDiscord     *pb.ReplyTarget
	}{
		{
			// Discord has never seen the message, but is told who wrote it.
			name:            "member with no copy",
			discordFeatures: both,
			wantDiscord:     &pb.ReplyTarget{Author: &pb.User{DisplayName: "Alice"}},
		},
		{name: "backend that cannot reply", wantDiscord: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := startGroupEnvWithIRCFeatures(t, replyFeature, tt.discordFeatures...)
			env.backend.send(channelChatKinds[0].build(testChannelPath, "m1", nil))
			original, _ := publishedMessage(t, env.events.next(t))
			// The relay isn't what this tests.
			relayed(t, env.discord)

			result := runAsync(func() (*pb.SendMessageResponse, error) {
				return env.plugin.SendMessage(env.ctx, &pb.SendMessageRequest{ChannelId: env.groupID, Text: "hi", ReplyToId: original})
			})

			// Each member is told what to reply to in its own channel.
			request, err := env.backend.recv()
			assert.NoError(t, err)
			assertProtoEqual(t, &pb.ReplyTarget{MessageId: "m1", Author: &pb.User{DisplayName: "Alice"}}, request.GetSendMessage().GetReplyTo())
			env.backend.reply(request, successWithIDs("i1"))

			request, err = env.discord.recv()
			assert.NoError(t, err)
			if tt.wantDiscord == nil {
				assert.Zero(t, request.GetSendMessage().GetReplyTo())
			} else {
				assertProtoEqual(t, tt.wantDiscord, request.GetSendMessage().GetReplyTo())
			}
			env.discord.reply(request, successWithIDs("d1"))

			got := waitFor(t, result, "result")
			assert.NoError(t, got.err)
			env.events.next(t)

			// Both copies are the one message plugins were given, so replying to it
			// names each member's own.
			ircReply, discordReply := env.replyInGroup(t, got.value.GetMessageId())
			assert.Equal(t, "i1", ircReply.GetMessageId())
			if tt.wantDiscord == nil {
				assert.Zero(t, discordReply)
			} else {
				assert.Equal(t, "d1", discordReply.GetMessageId())
			}
		})
	}
}

// replyInGroup has the plugin reply to a message in the group, answers both
// members' requests, and returns what each was told to reply to.
func (e *groupEnv) replyInGroup(t *testing.T, messageID string) (irc, discord *pb.ReplyTarget) {
	t.Helper()

	result := runAsync(func() (*pb.SendMessageResponse, error) {
		return e.plugin.SendMessage(e.ctx, &pb.SendMessageRequest{ChannelId: e.groupID, Text: "hi", ReplyToId: messageID})
	})
	request, err := e.backend.recv()
	assert.NoError(t, err)
	irc = request.GetSendMessage().GetReplyTo()
	e.backend.reply(request, successEvent(""))
	request, err = e.discord.recv()
	assert.NoError(t, err)
	discord = request.GetSendMessage().GetReplyTo()
	e.discord.reply(request, successEvent(""))

	assert.NoError(t, waitFor(t, result, "result").err)
	e.events.next(t)
	return irc, discord
}
