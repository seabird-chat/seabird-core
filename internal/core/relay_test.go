package core

import (
	"testing"

	"github.com/alecthomas/assert/v2"
	"github.com/seabird-chat/seabird-core/internal/pb"
)

// relayed waits for the next request to backend, which must be a relay, and
// answers it.
func relayed(t *testing.T, backend *fakeBackend) *pb.ChatRequest {
	t.Helper()

	request, err := backend.recv()
	assert.NoError(t, err)
	backend.reply(request, successEvent(""))
	return request
}

func messageFrom(channel, text string) *pb.ChatEvent {
	return &pb.ChatEvent{Tags: map[string]string{"backend/tag": "x"}, Inner: &pb.ChatEvent_Message{Message: &pb.MessageEvent{
		Source: chatSource(channel, "alice", "Alice"), Text: text,
	}}}
}

func TestRelaysIncludeTheAuthor(t *testing.T) {
	t.Parallel()

	env := startGroupEnv(t)
	env.discord.send(messageFrom("123", "hello"))

	// A backend that doesn't show authors gets them in the message, in bold.
	message := relayed(t, env.backend).GetSendMessage()
	assert.Equal(t, testChannelPath, message.GetChannelId())
	assert.Equal(t, "Alice (Discord): hello", message.GetText())
	assertProtoEqual(t, newContainerBlock(
		newBoldBlock(newTextBlock("Alice (Discord)")), newTextBlock(": "), newTextBlock("hello"),
	), message.GetRootBlock())
	assert.Equal(t, map[string]string{"backend/tag": "x"}, message.GetTags())
	assert.Zero(t, message.GetAuthor())

	// Plugins see the message once, and never the relay.
	assert.Equal(t, "hello", env.events.next(t).GetMessage().GetText())
	env.assertNothingPublished(t)

	// A backend with no display name is called by its type.
	env.backend.send(messageFrom(testChannelPath, "hi back"))
	assert.Equal(t, "Alice (irc): hi back", relayed(t, env.discord).GetSendMessage().GetText())
}

func TestRelaysToBackendsThatShowAuthors(t *testing.T) {
	t.Parallel()

	env := startGroupEnv(t, pb.BackendFeature_BACKEND_FEATURE_AUTHOR)
	env.backend.send(messageFrom(testChannelPath, "hello"))

	message := relayed(t, env.discord).GetSendMessage()
	assert.Equal(t, "123", message.GetChannelId())
	assert.Equal(t, "hello", message.GetText())
	assertProtoEqual(t, newTextBlock("hello"), message.GetRootBlock())
	assertProtoEqual(t, &pb.User{DisplayName: "Alice"}, message.GetAuthor())
	assertProtoEqual(t, &pb.Backend{Type: "irc"}, message.GetAuthorBackend())

	env.backend.send(&pb.ChatEvent{Inner: &pb.ChatEvent_Action{Action: &pb.ActionEvent{
		Source: chatSource(testChannelPath, "alice", "Alice"), Text: "waves",
	}}})
	action := relayed(t, env.discord).GetPerformAction()
	assert.Equal(t, "waves", action.GetText())
	assertProtoEqual(t, &pb.User{DisplayName: "Alice"}, action.GetAuthor())
}

func TestRelaysRebuildWhatWasTyped(t *testing.T) {
	t.Parallel()

	source := chatSource("123", "alice", "Alice")
	tests := []struct {
		name  string
		event *pb.ChatEvent
		want  string
	}{
		{"action", &pb.ChatEvent{Inner: &pb.ChatEvent_Action{Action: &pb.ActionEvent{
			Source: source, Text: "waves",
		}}}, "* Alice (Discord) waves"},
		{"command", &pb.ChatEvent{Inner: &pb.ChatEvent_Command{Command: &pb.CommandEvent{
			Source: source, Command: "help", Arg: "foo",
		}}}, "Alice (Discord): !help foo"},
		{"command without an argument", &pb.ChatEvent{Inner: &pb.ChatEvent_Command{Command: &pb.CommandEvent{
			Source: source, Command: "help",
		}}}, "Alice (Discord): !help"},
		{"mention", &pb.ChatEvent{Inner: &pb.ChatEvent_Mention{Mention: &pb.MentionEvent{
			Source: source, Text: "hi",
		}}}, "Alice (Discord): seabird: hi"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := startGroupEnv(t)
			env.discord.send(tt.event)
			assert.Equal(t, tt.want, relayed(t, env.backend).GetSendMessage().GetText())
		})
	}
}

func TestRelaysKeepTheirOrder(t *testing.T) {
	t.Parallel()

	env := startGroupEnv(t)
	for _, text := range []string{"one", "two", "three"} {
		env.discord.send(messageFrom("123", text))
	}
	for _, text := range []string{"one", "two", "three"} {
		assert.Equal(t, "Alice (Discord): "+text, relayed(t, env.backend).GetSendMessage().GetText())
	}
}

func TestOnlyGroupsRelay(t *testing.T) {
	t.Parallel()

	env := startGroupEnv(t)
	env.discord.send(joinEvent("456", "#solo", ""))
	env.discord.send(messageFrom("456", "alone"))
	env.discord.send(messageFrom("123", "grouped"))

	// The first relay is the grouped message, so the other wasn't relayed.
	assert.Equal(t, "Alice (Discord): grouped", relayed(t, env.backend).GetSendMessage().GetText())
}

func TestRelaysSkipDisconnectedMembers(t *testing.T) {
	t.Parallel()

	env := startGroupEnv(t)
	env.backend.cancel()
	env.waitForBackend(t, testBackendKey, false)

	// The message still reaches plugins.
	env.discord.send(messageFrom("123", "hello"))
	for {
		if event := env.events.next(t); event.GetMessage() != nil {
			assert.Equal(t, "hello", event.GetMessage().GetText())
			break
		}
	}
}

func TestFullRelayQueuesDrop(t *testing.T) {
	t.Parallel()

	server := newTestServer(t)
	b := &backend{relays: make(chan relay, 1)}

	// Neither call waits, and only the first relay is kept.
	server.queueRelay(t.Context(), b, relay{channelID: "first"})
	server.queueRelay(t.Context(), b, relay{channelID: "second"})
	assert.Equal(t, "first", (<-b.relays).channelID)
	assert.Equal(t, 0, len(b.relays))
}

func TestRelaysDescribeTheAuthorsBackend(t *testing.T) {
	t.Parallel()

	target := &backend{features: map[pb.BackendFeature]bool{pb.BackendFeature_BACKEND_FEATURE_AUTHOR: true}}
	from := &Backend{ID: "sbb_from", Type: "discord", Name: "guild", DisplayName: "Discord"}
	content := chatContent{author: &pb.User{Id: "sbu_alice", DisplayName: "Alice"}, body: newTextBlock("hi")}

	// Only what describes the author is passed on, never seabird IDs.
	message := relayRequest(target, Channel{ExternalID: "#chan"}, from, content, nil).GetSendMessage()
	assertProtoEqual(t, &pb.User{DisplayName: "Alice"}, message.GetAuthor())
	assertProtoEqual(t, &pb.Backend{Type: "discord", DisplayName: "Discord"}, message.GetAuthorBackend())
}

func TestPluginsSeeBackendDisplayNames(t *testing.T) {
	t.Parallel()

	env := startGroupEnv(t)
	resp, err := env.plugin.ListBackends(env.ctx, &pb.ListBackendsRequest{})
	assert.NoError(t, err)
	assertProtosEqual(t, []*pb.Backend{
		{Id: env.discordID, Type: "discord", Connected: true, DisplayName: "Discord"},
		{Id: env.backendID, Type: "irc", Connected: true},
	}, resp.GetBackends())
}

// relayReplyTo is what a relay asks its backend to reply to.
func relayReplyTo(t *testing.T, request *pb.ChatRequest) *pb.ReplyTarget {
	t.Helper()

	switch inner := request.GetInner().(type) {
	case *pb.ChatRequest_SendMessage:
		return inner.SendMessage.GetReplyTo()
	case *pb.ChatRequest_PerformAction:
		return inner.PerformAction.GetReplyTo()
	}
	t.Fatalf("not a relay: %v", request)
	return nil
}

func TestRelaysRecordTheirMessageIDs(t *testing.T) {
	t.Parallel()

	env := startGroupEnvWithIRCFeatures(t, replyFeature, replyFeature...)
	env.discord.send(channelChatKinds[0].build("123", "d1", nil))
	original, _ := publishedMessage(t, env.events.next(t))

	// The relayed copy, whatever parts it was split into, is the same message.
	request, err := env.backend.recv()
	assert.NoError(t, err)
	env.backend.reply(request, successWithIDs("i1", "i2"))
	// Relays are recorded in the background, and nothing at the boundary says
	// when that is done.
	eventually(t, "the relay to be recorded", func() bool { return env.countMessageCopies(t, original) == 3 })

	// Each member is told its own first copy.
	ircReply, discordReply := env.replyInGroup(t, original)
	assert.Equal(t, "i1", ircReply.GetMessageId())
	assert.Equal(t, "d1", discordReply.GetMessageId())
	for _, nativeID := range []string{"i1", "i2"} {
		env.backend.send(channelChatKinds[0].build(testChannelPath, "r"+nativeID, &pb.MessageRef{Id: nativeID}))
		_, ref := publishedMessage(t, env.events.next(t))
		assert.Equal(t, original, ref.GetId(), nativeID)
		request, err = env.discord.recv()
		assert.NoError(t, err)
		env.discord.reply(request, successEvent(""))
	}

	// A relay that fails gives IRC nothing to reply to.
	env.discord.send(channelChatKinds[0].build("123", "d2", nil))
	second, _ := publishedMessage(t, env.events.next(t))
	request, err = env.backend.recv()
	assert.NoError(t, err)
	env.backend.reply(request, &pb.ChatEvent{Inner: &pb.ChatEvent_Failed{Failed: &pb.FailedChatEvent{Reason: "nope"}}})
	ircReply, discordReply = env.replyInGroup(t, second)
	assert.Equal(t, "", ircReply.GetMessageId())
	assert.Equal(t, "d2", discordReply.GetMessageId())
}

func TestRelaysTranslateReplies(t *testing.T) {
	t.Parallel()

	author := pb.BackendFeature_BACKEND_FEATURE_AUTHOR
	tests := []struct {
		name      string
		features  []pb.BackendFeature
		kind      chatKind
		wantReply bool
	}{
		{"message", replyFeature, channelChatKinds[0], true},
		{"mention", replyFeature, channelChatKinds[1], true},
		{"action", replyFeature, channelChatKinds[2], true},
		{"command", replyFeature, channelChatKinds[3], true},
		{"message to a backend showing authors", []pb.BackendFeature{pb.BackendFeature_BACKEND_FEATURE_REPLY, author}, channelChatKinds[0], true},
		{"action to a backend showing authors", []pb.BackendFeature{pb.BackendFeature_BACKEND_FEATURE_REPLY, author}, channelChatKinds[2], true},
		{"message to a backend that cannot reply", nil, channelChatKinds[0], false},
		{"message to a backend showing authors that cannot reply", []pb.BackendFeature{author}, channelChatKinds[0], false},
		{"action to a backend showing authors that cannot reply", []pb.BackendFeature{author}, channelChatKinds[2], false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := startGroupEnvWithIRCFeatures(t, replyFeature, tt.features...)

			// Discord's message is relayed to IRC, where it has a native ID of its own.
			env.discord.send(channelChatKinds[0].build("123", "d1", nil))
			original, _ := publishedMessage(t, env.events.next(t))
			request, err := env.backend.recv()
			assert.NoError(t, err)
			assert.Zero(t, request.GetSendMessage().GetReplyTo())
			env.backend.reply(request, successWithIDs("i1"))
			// Relays are recorded in the background, and nothing at the boundary says
			// when that is done.
			eventually(t, "the relay to be recorded", func() bool { return env.countMessageCopies(t, original) == 2 })
			aliceID := env.userIDFor(t, env.discordID, "alice")

			// A reply to that copy is a reply to the original: plugins see it with
			// the original's ID and author, and Discord's own ID is what Discord is
			// told to reply to.
			env.backend.send(tt.kind.build(testChannelPath, "i2", &pb.MessageRef{Id: "i1"}))
			reply, ref := publishedMessage(t, env.events.next(t))
			assert.Equal(t, original, ref.GetId())
			assertProtoEqual(t, &pb.User{Id: aliceID, DisplayName: "Alice"}, ref.GetAuthor())

			request, err = env.discord.recv()
			assert.NoError(t, err)
			replyTo := relayReplyTo(t, request)
			if tt.wantReply {
				assertProtoEqual(t, &pb.ReplyTarget{MessageId: "d1", Author: &pb.User{DisplayName: "Alice"}}, replyTo)
			} else {
				assert.Zero(t, replyTo)
			}
			env.discord.reply(request, successWithIDs("d2"))

			// The relay of the reply is recorded too, so it can be replied to.
			// As above.
			eventually(t, "the reply's relay to be recorded", func() bool { return env.countMessageCopies(t, reply) == 2 })
			env.discord.send(channelChatKinds[0].build("123", "d3", &pb.MessageRef{Id: "d2"}))
			_, ref = publishedMessage(t, env.events.next(t))
			assert.Equal(t, reply, ref.GetId())
		})
	}
}

func TestRelaysReplyToMessagesTheTargetDoesNotHave(t *testing.T) {
	t.Parallel()

	env := startGroupEnvWithIRCFeatures(t, replyFeature, replyFeature...)

	// Discord never reports an ID for IRC's message, so it has no copy of it.
	env.backend.send(channelChatKinds[0].build(testChannelPath, "i1", nil))
	env.events.next(t)
	request, err := env.discord.recv()
	assert.NoError(t, err)
	env.discord.reply(request, successEvent(""))

	env.backend.send(channelChatKinds[0].build(testChannelPath, "i2", &pb.MessageRef{Id: "i1"}))
	env.events.next(t)
	request, err = env.discord.recv()
	assert.NoError(t, err)
	assertProtoEqual(t, &pb.ReplyTarget{Author: &pb.User{DisplayName: "Alice"}}, relayReplyTo(t, request))
}
