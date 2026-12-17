package core

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/assert/v2"
	"github.com/seabird-chat/seabird-core/internal/pb"
	"google.golang.org/grpc/codes"
)

// metricValues collects every series, keyed like name{label="value"} with the
// labels in alphabetical order. A histogram's value is its number of samples.
func metricValues(t *testing.T, s *Server) map[string]float64 {
	t.Helper()

	families, err := s.metrics().registry.Gather()
	assert.NoError(t, err)

	values := make(map[string]float64)
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			key := family.GetName()
			var labels []string
			for _, label := range metric.GetLabel() {
				labels = append(labels, fmt.Sprintf("%s=%q", label.GetName(), label.GetValue()))
			}
			if len(labels) > 0 {
				key += "{" + strings.Join(labels, ",") + "}"
			}

			switch {
			case metric.GetHistogram() != nil:
				values[key] = float64(metric.GetHistogram().GetSampleCount())
			case metric.GetGauge() != nil:
				values[key] = metric.GetGauge().GetValue()
			default:
				values[key] = metric.GetCounter().GetValue()
			}
		}
	}
	return values
}

// metric returns the value of one series, or -1 if it doesn't exist.
func (e *testEnv) metric(t *testing.T, series string) float64 {
	t.Helper()

	if value, ok := metricValues(t, e.server)[series]; ok {
		return value
	}
	return -1
}

func TestMetricsCountRPCs(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	_, err := env.plugin.GetCoreInfo(env.ctx, &pb.CoreInfoRequest{})
	assert.NoError(t, err)
	_, err = env.plugin.GetChannelInfo(env.ctx, &pb.ChannelInfoRequest{ChannelId: "sbc_missing"})
	assert.Error(t, err)
	assert.Equal(t, 1.0, env.metric(t, `seabird_rpcs_total{client="test-plugin",code="OK",method="GetCoreInfo"}`))
	assert.Equal(t, 1.0, env.metric(t, `seabird_rpcs_total{client="test-plugin",code="NotFound",method="GetChannelInfo"}`))

	// A caller that fails to authenticate isn't named.
	_, err = env.plugin.GetCoreInfo(pluginContext(t, "wrong"), &pb.CoreInfoRequest{})
	assert.Error(t, err)
	assert.Equal(t, 1.0, env.metric(t, `seabird_rpcs_total{client="",code="Unauthenticated",method="GetCoreInfo"}`))
}

func TestMetricsSurviveInvalidTokenNames(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	env.insertToken(t, "bad\xff", "bad-token")
	_, err := env.plugin.GetCoreInfo(pluginContext(t, "bad-token"), &pb.CoreInfoRequest{})
	assert.NoError(t, err)
	assert.Equal(t, 1.0, env.metric(t, fmt.Sprintf(
		`seabird_rpcs_total{client=%q,code="OK",method="GetCoreInfo"}`, "bad�")))
}

func TestServeMetrics(t *testing.T) {
	t.Parallel()

	server := newTestServer(t)
	server.Version = "v1.2.3"
	listener := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := callAsync(func() error { return server.ServeMetrics(ctx, listener) })

	// The client keeps its connection open between requests and afterwards.
	client := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(client.CloseIdleConnections)
	request := func(method, path string) (int, string) {
		req, err := http.NewRequestWithContext(ctx, method, "http://"+listener.Addr().String()+path, nil)
		assert.NoError(t, err)
		resp, err := client.Do(req)
		assert.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		assert.NoError(t, err)
		return resp.StatusCode, string(body)
	}

	for _, path := range []string{"/", "/debug/pprof/"} {
		code, _ := request(http.MethodGet, path)
		assert.Equal(t, http.StatusNotFound, code, path)
	}
	code, _ := request(http.MethodPost, "/metrics")
	assert.Equal(t, http.StatusMethodNotAllowed, code)

	code, body := request(http.MethodGet, "/metrics")
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, `seabird_build_info{version="v1.2.3"} 1`)
	assert.Contains(t, body, "go_goroutines")
	if runtime.GOOS == "linux" {
		assert.Contains(t, body, "process_")
	}

	cancel()
	assert.NoError(t, waitFor(t, served, "the metrics server to stop"))
}

func TestServeMetricsReportsListenerFailures(t *testing.T) {
	t.Parallel()

	closed := listen(t)
	assert.NoError(t, closed.Close())
	assert.Error(t, newTestServer(t).ServeMetrics(context.Background(), closed))
}

func TestMetricsDescribeChannels(t *testing.T) {
	t.Parallel()

	env := startGroupEnv(t)
	channelInfo := func(pluginID string) string {
		return fmt.Sprintf(`seabird_channel_info{backend_id=%q,channel_id=%q,name="#main",plugin_channel_id=%q}`,
			env.discordID, env.discordChan, pluginID)
	}
	assert.Equal(t, 1.0, env.metric(t, channelInfo(env.groupID)))
	assert.Equal(t, 1.0, env.metric(t, fmt.Sprintf(
		`seabird_plugin_channel_info{grouped="true",name="main",plugin_channel_id=%q}`, env.groupID)))

	// Group changes are made by another process, so they show up by themselves.
	assert.NoError(t, env.server.DB.RemoveFromChannelGroup(context.Background(), env.groupID, env.discordChan))
	assert.Equal(t, 1.0, env.metric(t, channelInfo(env.discordChan)))
	assert.Equal(t, -1.0, env.metric(t, channelInfo(env.groupID)))
	assert.Equal(t, 1.0, env.metric(t, fmt.Sprintf(
		`seabird_plugin_channel_info{grouped="false",name="#main",plugin_channel_id=%q}`, env.discordChan)))
}

func TestMetricsDescribeBackends(t *testing.T) {
	t.Parallel()

	env := startGroupEnv(t)
	connected := func(id string) float64 {
		return env.metric(t, fmt.Sprintf(`seabird_backend_connected{backend_id=%q}`, id))
	}

	// A backend with no display name goes by the name in its hello.
	assert.Equal(t, 1.0, env.metric(t, fmt.Sprintf(
		`seabird_backend_info{backend_id=%q,backend_type="discord",name="Discord"}`, env.discordID)))
	assert.Equal(t, 1.0, env.metric(t, fmt.Sprintf(
		`seabird_backend_info{backend_id=%q,backend_type="irc",name="libera"}`, env.backendID)))
	assert.Equal(t, 1.0, connected(env.discordID))
	assert.Equal(t, 1.0, connected(env.backendID))

	env.discord.cancel()
	env.waitForBackend(t, discordBackendKey, false)
	assert.Equal(t, 0.0, connected(env.discordID))
	assert.Equal(t, 1.0, connected(env.backendID))
}

// A backend can report private chat as a channel with no name, whose external
// ID says who it's with.
func TestMetricsHideExternalIDs(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	channel, _, err := env.server.DB.RecordChannel(context.Background(), env.backendID, "dm-with-alice")
	assert.NoError(t, err)
	assert.Equal(t, 1.0, env.metric(t, fmt.Sprintf(
		`seabird_channel_info{backend_id=%q,channel_id=%q,name=%q,plugin_channel_id=%q}`,
		env.backendID, channel.ID, channel.ID, channel.ID)))
	for series := range metricValues(t, env.server) {
		assert.NotContains(t, series, "dm-with-alice")
	}
}

func TestMetricsDescribeEmptyGroups(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	group, err := env.server.DB.CreateChannelGroup(context.Background(), "bad\xff")
	assert.NoError(t, err)
	assert.Equal(t, 1.0, env.metric(t, fmt.Sprintf(
		`seabird_plugin_channel_info{grouped="true",name=%q,plugin_channel_id=%q}`, "bad�", group.ID)))
}

func TestMetricsWithoutTheDatabase(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	channelInfo := fmt.Sprintf(`seabird_channel_info{backend_id=%q,channel_id=%q,name=%q,plugin_channel_id=%q}`,
		env.backendID, env.channelID, testChannelPath, env.channelID)
	assert.Equal(t, 1.0, env.metric(t, channelInfo))

	env.breakDatabase(t)
	assert.Equal(t, -1.0, env.metric(t, channelInfo))
	assert.Equal(t, 1.0, env.metric(t, `seabird_build_info{version=""}`))
}

func TestMetricsCountChatEvents(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	chatEvents := func(event string) float64 {
		return env.metric(t, fmt.Sprintf(`seabird_chat_events_total{backend_id=%q,event=%q}`, env.backendID, event))
	}

	env.backend.send(messageFrom(testChannelPath, "hi"))
	assert.Equal(t, "hi", env.events.next(t).GetMessage().GetText())
	assert.Equal(t, 1.0, chatEvents("message"))
	// The client can get an event before the server has counted it.
	eventually(t, "the event to be counted", func() bool {
		return env.metric(t, `seabird_events_published_total{event="message"}`) == 1
	})

	// An event with nothing in it still ends the stream.
	env.backend.send(&pb.ChatEvent{})
	_, err := env.backend.recv()
	assertStatus(t, err, codes.InvalidArgument, "missing inner event")
	assert.Equal(t, 1.0, chatEvents("unknown"))
}

func TestMetricsCountEventsSent(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	eventsSent := func() float64 { return env.metric(t, `seabird_events_sent_total{client="test-plugin"}`) }

	// The client can get an event before the server has counted it.
	env.backend.send(messageFrom(testChannelPath, "first"))
	assert.Equal(t, "first", env.events.next(t).GetMessage().GetText())
	eventually(t, "the event to be counted", func() bool { return eventsSent() >= 1 })
	before := eventsSent()

	env.backend.send(messageFrom(testChannelPath, "second"))
	assert.Equal(t, "second", env.events.next(t).GetMessage().GetText())
	eventually(t, "the next event to be counted", func() bool { return eventsSent() > before })
}

func TestMetricsTimeBackendRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		result  string
		timeout time.Duration
		finish  func(env *testEnv, request *pb.ChatRequest, cancel context.CancelFunc)
	}{
		{result: "ok", finish: func(env *testEnv, request *pb.ChatRequest, _ context.CancelFunc) {
			env.backend.reply(request, successEvent(""))
		}},
		{result: "failed", finish: func(env *testEnv, request *pb.ChatRequest, _ context.CancelFunc) {
			env.backend.reply(request, refusedEvent())
		}},
		{result: "timeout", timeout: 50 * time.Millisecond, finish: func(*testEnv, *pb.ChatRequest, context.CancelFunc) {}},
		{result: "disconnected", finish: func(env *testEnv, _ *pb.ChatRequest, _ context.CancelFunc) {
			env.backend.cancel()
		}},
		{result: "canceled", finish: func(_ *testEnv, _ *pb.ChatRequest, cancel context.CancelFunc) {
			cancel()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.result, func(t *testing.T) {
			t.Parallel()

			env := startTestEnv(t, func(s *Server) { s.RequestTimeout = cmp.Or(tt.timeout, 30*time.Second) })
			ctx, cancel := context.WithCancel(env.ctx)
			defer cancel()
			result := env.sendMessage(ctx, "hi")
			request, err := env.backend.recv()
			assert.NoError(t, err)
			tt.finish(env, request, cancel)
			waitFor(t, result, "result")

			// A caller that gives up returns before the server does.
			series := fmt.Sprintf(`seabird_backend_request_duration_seconds{backend_id=%q,request="send_message",result=%q}`,
				env.backendID, tt.result)
			eventually(t, "the request to be counted", func() bool { return env.metric(t, series) == 1 })
		})
	}
}

func TestMetricsCountEventStreams(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	streams := func() float64 { return env.metric(t, `seabird_event_streams{client="test-plugin"}`) }
	assert.Equal(t, 1.0, streams())

	_, leave := env.openEvents(t, nil)
	assert.Equal(t, 2.0, streams())
	leave()
	eventually(t, "the stream to end", func() bool { return streams() == 1 })
}

func TestMetricsCountLaggedStreams(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	stream, _ := env.openEvents(t, nil)

	// As in TestStreamEventsDisconnectSlowPlugins, these fill the connection's
	// window while the plugin isn't reading.
	huge := &pb.Event{Inner: &pb.Event_Message{Message: &pb.MessageEvent{Text: strings.Repeat("x", 1<<20)}}}
	for range 200 {
		env.publishDirectly(t, huge)
	}
	var err error
	for err == nil {
		_, err = stream.recv(t)
	}
	assertStatus(t, err, codes.Unavailable, "fell behind reading events")
	// The env's own stream isn't being read either, so it can lag too.
	assert.True(t, env.metric(t, `seabird_event_streams_lagged_total{client="test-plugin"}`) >= 1)
}

// channelMessages returns how many copies of messages a channel has had.
func (e *testEnv) channelMessages(t *testing.T, channelID, direction, result string) float64 {
	t.Helper()

	return e.metric(t, fmt.Sprintf(`seabird_channel_messages_total{channel_id=%q,direction=%q,result=%q}`,
		channelID, direction, result))
}

// messages returns how many messages a channel has had, as plugins see it.
func (e *testEnv) messages(t *testing.T, pluginChannelID, source string) float64 {
	t.Helper()

	return e.metric(t, fmt.Sprintf(`seabird_messages_total{plugin_channel_id=%q,source=%q}`, pluginChannelID, source))
}

// privateMessages returns how many private messages a backend has had.
func (e *testEnv) privateMessages(t *testing.T, direction, result string) float64 {
	t.Helper()

	return e.metric(t, fmt.Sprintf(`seabird_private_messages_total{backend_id=%q,direction=%q,result=%q}`,
		e.backendID, direction, result))
}

// refusedEvent is a Failed reply, for use with fakeBackend.reply.
func refusedEvent() *pb.ChatEvent {
	return &pb.ChatEvent{Inner: &pb.ChatEvent_Failed{Failed: &pb.FailedChatEvent{Reason: "no"}}}
}

func TestMetricsCountGroupSends(t *testing.T) {
	t.Parallel()

	env := startGroupEnv(t)
	result := env.sendToGroup(env.channelID)
	request, err := env.backend.recv()
	assert.NoError(t, err)
	env.backend.reply(request, successEvent(""))
	request, err = env.discord.recv()
	assert.NoError(t, err)
	env.discord.reply(request, refusedEvent())
	assert.NoError(t, waitFor(t, result, "result"))

	// One message to the group, and one copy for each member.
	assert.Equal(t, 1.0, env.messages(t, env.groupID, "plugin"))
	assert.Equal(t, 1.0, env.channelMessages(t, env.channelID, "sent", "ok"))
	assert.Equal(t, 1.0, env.channelMessages(t, env.discordChan, "sent", "error"))
}

func TestMetricsCountRelays(t *testing.T) {
	t.Parallel()

	env := startGroupEnv(t)
	env.discord.send(messageFrom("123", "one"))
	relayed(t, env.backend)
	eventually(t, "the relay to be counted", func() bool {
		return env.channelMessages(t, env.channelID, "relayed", "ok") == 1
	})
	assert.Equal(t, 1.0, env.messages(t, env.groupID, "chat"))
	assert.Equal(t, 1.0, env.channelMessages(t, env.discordChan, "received", "ok"))
	assert.Equal(t, 0.0, env.channelMessages(t, env.channelID, "received", "ok"))

	env.discord.send(messageFrom("123", "two"))
	request, err := env.backend.recv()
	assert.NoError(t, err)
	env.backend.reply(request, refusedEvent())
	eventually(t, "the refused relay to be counted", func() bool {
		return env.channelMessages(t, env.channelID, "relayed", "error") == 1
	})
}

func TestMetricsCountOfflineMembers(t *testing.T) {
	t.Parallel()

	env := startGroupEnv(t)
	env.backend.cancel()
	env.waitForBackend(t, testBackendKey, false)

	env.discord.send(messageFrom("123", "hello"))
	eventually(t, "the relay to be counted", func() bool {
		return env.channelMessages(t, env.channelID, "relayed", "offline") == 1
	})

	result := env.sendToGroup(env.groupID)
	request, err := env.discord.recv()
	assert.NoError(t, err)
	env.discord.reply(request, successEvent(""))
	assert.NoError(t, waitFor(t, result, "result"))
	assert.Equal(t, 1.0, env.channelMessages(t, env.channelID, "sent", "offline"))
}

func TestMetricsCountAbandonedRelays(t *testing.T) {
	t.Parallel()

	env := startGroupEnv(t)
	b := env.server.backends.get(env.backendID)
	for _, text := range []string{"one", "two", "three"} {
		env.discord.send(messageFrom("123", text))
	}

	// The first relay waits for an answer, with the others behind it.
	_, err := env.backend.recv()
	assert.NoError(t, err)
	eventually(t, "the other relays to be queued", func() bool { return len(b.relays) == 2 })
	env.backend.cancel()

	eventually(t, "the relays to be counted", func() bool {
		return env.channelMessages(t, env.channelID, "relayed", "error") == 1 &&
			env.channelMessages(t, env.channelID, "relayed", "offline") == 2
	})
}

func TestMetricsCountPrivateMessages(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	alice := &pb.User{Id: "alice", DisplayName: "Alice"}
	env.backend.send(&pb.ChatEvent{Inner: &pb.ChatEvent_PrivateMessage{PrivateMessage: &pb.PrivateMessageEvent{
		Source: alice, Text: "psst",
	}}})
	env.backend.send(&pb.ChatEvent{Inner: &pb.ChatEvent_PrivateAction{PrivateAction: &pb.PrivateActionEvent{
		Source: alice, Text: "winks",
	}}})
	eventually(t, "private chat to be counted", func() bool { return env.privateMessages(t, "received", "ok") == 2 })

	target := aliceSmith(t, env)
	send := func() <-chan error {
		return callAsync(func() error {
			_, err := env.plugin.SendPrivateMessage(env.ctx, &pb.SendPrivateMessageRequest{UserId: target, Text: "hi"})
			return err
		})
	}
	result := send()
	request, err := env.backend.recv()
	assert.NoError(t, err)
	env.backend.reply(request, successEvent(""))
	assert.NoError(t, waitFor(t, result, "result"))
	assert.Equal(t, 1.0, env.privateMessages(t, "sent", "ok"))

	env.backend.cancel()
	env.waitForBackend(t, testBackendKey, false)
	assertStatus(t, waitFor(t, send(), "result"), codes.Unavailable, "backend not connected")
	assert.Equal(t, 1.0, env.privateMessages(t, "sent", "offline"))
}

func TestMetricsIgnoreUnknownTargets(t *testing.T) {
	t.Parallel()

	env := startTestEnv(t)
	_, err := env.plugin.SendMessage(env.ctx, &pb.SendMessageRequest{ChannelId: "sbc_missing", Text: "hi"})
	assertStatus(t, err, codes.NotFound, "channel not found")
	for series := range metricValues(t, env.server) {
		assert.NotContains(t, series, "sbc_missing")
	}
}

func TestMetricsStartAtZero(t *testing.T) {
	t.Parallel()

	server := newTestServer(t)
	ctx := context.Background()
	backend, err := server.DB.ConnectBackend(ctx, "irc", "old", "")
	assert.NoError(t, err)
	channel, _, err := server.DB.RecordChannel(ctx, backend.ID, "#old")
	assert.NoError(t, err)

	conn, _ := serveTestServer(t, server)
	_, err = pb.NewSeabirdClient(conn).GetCoreInfo(pluginContext(t, testToken), &pb.CoreInfoRequest{})
	assert.NoError(t, err)
	assertMessagesAtZero(t, server, backend.ID, channel.ID)

	// Backends and channels that show up later start at zero too.
	env := startTestEnv(t)
	assertMessagesAtZero(t, env.server, env.backendID, env.channelID)
}

// assertMessagesAtZero checks that an ungrouped channel and its backend have
// every message counter, and that none has counted anything.
func assertMessagesAtZero(t *testing.T, server *Server, backendID, channelID string) {
	t.Helper()

	values := metricValues(t, server)
	want := []string{
		fmt.Sprintf(`seabird_messages_total{plugin_channel_id=%q,source="chat"}`, channelID),
		fmt.Sprintf(`seabird_messages_total{plugin_channel_id=%q,source="plugin"}`, channelID),
	}
	for _, labels := range []string{
		`direction="received",result="ok"`,
		`direction="sent",result="ok"`,
		`direction="sent",result="error"`,
		`direction="sent",result="offline"`,
	} {
		want = append(want,
			fmt.Sprintf(`seabird_channel_messages_total{channel_id=%q,%s}`, channelID, labels),
			fmt.Sprintf(`seabird_private_messages_total{backend_id=%q,%s}`, backendID, labels))
	}
	for _, result := range []string{"ok", "error", "offline", "dropped"} {
		want = append(want, fmt.Sprintf(
			`seabird_channel_messages_total{channel_id=%q,direction="relayed",result=%q}`, channelID, result))
	}
	for _, series := range want {
		value, ok := values[series]
		assert.True(t, ok, "missing %s", series)
		assert.Equal(t, 0.0, value, series)
	}
}

func TestMetricsCountDroppedRelays(t *testing.T) {
	t.Parallel()

	server := newTestServer(t)
	b := &backend{relays: make(chan relay, 1)}
	server.queueRelay(t.Context(), b, relay{channelID: "first"})
	server.queueRelay(t.Context(), b, relay{channelID: "second"})

	values := metricValues(t, server)
	assert.Equal(t, 1.0, values[`seabird_channel_messages_total{channel_id="second",direction="relayed",result="dropped"}`])
	assert.Equal(t, 0.0, values[`seabird_channel_messages_total{channel_id="first",direction="relayed",result="dropped"}`])
}
