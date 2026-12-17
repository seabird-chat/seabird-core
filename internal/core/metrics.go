package core

import (
	"errors"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/seabird-chat/seabird-core/internal/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Labels on message metrics. A message's source is where it came from, and its
// direction is how a copy of it got to or from a backend.
const (
	sourceChat   = "chat"
	sourcePlugin = "plugin"

	directionReceived = "received" // from a backend
	directionSent     = "sent"     // by a plugin
	directionRelayed  = "relayed"  // from another member of the channel's group

	resultOK      = "ok"
	resultError   = "error"   // it may have been sent anyway, such as after a timeout
	resultOffline = "offline" // the backend wasn't connected
	resultDropped = "dropped" // the backend's relay queue was full
)

// metrics are what a Server counts about itself. They're always kept, whether
// or not anything serves them.
//
// Labels must never hold anything about a user or a message. Channels and
// backends are labelled by ID, and resourceCollector gives their names.
type metrics struct {
	registry *prometheus.Registry

	rpcs *prometheus.CounterVec // by method, client and code

	messages        *prometheus.CounterVec // by plugin_channel_id and source
	channelMessages *prometheus.CounterVec // by channel_id, direction and result
	privateMessages *prometheus.CounterVec // by backend_id, direction and result

	chatEvents      *prometheus.CounterVec   // by backend_id and event
	backendRequests *prometheus.HistogramVec // by backend_id, request and result

	eventsPublished    *prometheus.CounterVec // by event
	eventStreams       *prometheus.GaugeVec   // by client
	eventsSent         *prometheus.CounterVec // by client
	eventStreamsLagged *prometheus.CounterVec // by client
}

func newMetrics(s *Server) *metrics {
	m := &metrics{
		registry: prometheus.NewRegistry(),
		rpcs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "seabird_rpcs_total",
			Help: "Calls that have ended, from plugins and backends.",
		}, []string{"method", "client", "code"}),

		messages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "seabird_messages_total",
			Help: "Messages in each channel as plugins see it, counted once however many channels are in its group.",
		}, []string{"plugin_channel_id", "source"}),
		channelMessages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "seabird_channel_messages_total",
			Help: "Copies of messages received from, sent to and relayed to each channel.",
		}, []string{"channel_id", "direction", "result"}),
		privateMessages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "seabird_private_messages_total",
			Help: "Private messages received from and sent to each backend.",
		}, []string{"backend_id", "direction", "result"}),

		chatEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "seabird_chat_events_total",
			Help: "Everything a backend has sent after its hello, including replies to requests.",
		}, []string{"backend_id", "event"}),
		backendRequests: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "seabird_backend_request_duration_seconds",
			Help:    "How long requests to backends took, including time spent queued, and how they ended.",
			Buckets: prometheus.DefBuckets,
		}, []string{"backend_id", "request", "result"}),

		eventsPublished: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "seabird_events_published_total",
			Help: "Events published to plugins, each counted once.",
		}, []string{"event"}),
		eventStreams: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "seabird_event_streams",
			Help: "Open plugin event streams.",
		}, []string{"client"}),
		eventsSent: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "seabird_events_sent_total",
			Help: "Events sent to each plugin.",
		}, []string{"client"}),
		eventStreamsLagged: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "seabird_event_streams_lagged_total",
			Help: "Event streams ended because the plugin fell behind.",
		}, []string{"client"}),
	}

	buildInfo := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "seabird_build_info",
		Help: "The running version. Always 1.",
	}, []string{"version"})
	buildInfo.WithLabelValues(labelValue(s.Version)).Set(1)

	m.registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		buildInfo,
		&resourceCollector{server: s},
		m.rpcs,
		m.messages,
		m.channelMessages,
		m.privateMessages,
		m.chatEvents,
		m.backendRequests,
		m.eventsPublished,
		m.eventStreams,
		m.eventsSent,
		m.eventStreamsLagged,
	)
	return m
}

// metrics returns the server's metrics, creating them the first time.
func (s *Server) metrics() *metrics {
	s.metricsOnce.Do(func() { s.metricsValue = newMetrics(s) })
	return s.metricsValue
}

// initChannel starts a channel's message counters at zero. Prometheus can't
// see the first increase of a counter that doesn't exist yet.
func (m *metrics) initChannel(c Channel) {
	for _, source := range []string{sourceChat, sourcePlugin} {
		m.messages.WithLabelValues(c.pluginID(), source)
	}
	m.channelMessages.WithLabelValues(c.ID, directionReceived, resultOK)
	for _, result := range []string{resultOK, resultError, resultOffline} {
		m.channelMessages.WithLabelValues(c.ID, directionSent, result)
		m.channelMessages.WithLabelValues(c.ID, directionRelayed, result)
	}
	m.channelMessages.WithLabelValues(c.ID, directionRelayed, resultDropped)
}

// initBackend starts a backend's private message counters at zero.
func (m *metrics) initBackend(id string) {
	m.privateMessages.WithLabelValues(id, directionReceived, resultOK)
	for _, result := range []string{resultOK, resultError, resultOffline} {
		m.privateMessages.WithLabelValues(id, directionSent, result)
	}
}

// deliveryResult labels how sending a message to a backend ended.
func deliveryResult(err error) string {
	switch {
	case err == nil:
		return resultOK
	case errors.Is(err, errBackendNotConnected):
		return resultOffline
	default:
		return resultError
	}
}

// labelValue makes a name safe to use as a label. Prometheus panics on labels
// that aren't valid UTF-8, and names set from the command line may not be.
func labelValue(name string) string {
	return strings.ToValidUTF8(name, "�")
}

// innerName names what's in an event or request by its protocol field, such as
// "send_message", or "unknown" if it's empty or newer than this version.
func innerName(m proto.Message) string {
	message := m.ProtoReflect()
	inner := message.Descriptor().Oneofs().ByName("inner")
	if inner == nil {
		return "unknown"
	}
	field := message.WhichOneof(inner)
	if field == nil {
		return "unknown"
	}
	return string(field.Name())
}

// requestResult labels how a request to a backend ended, from what
// issueRequest returns.
func requestResult(reply *pb.ChatEvent, err error) string {
	switch {
	case err == nil && reply.GetFailed() != nil:
		return "failed"
	case err == nil:
		return "ok"
	case errors.Is(err, errBackendDisconnected):
		return "disconnected"
	case status.Code(err) == codes.DeadlineExceeded:
		return "timeout"
	default:
		return "canceled"
	}
}
