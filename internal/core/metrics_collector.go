package core

import (
	"cmp"
	"context"
	"strconv"
	"time"

	"github.com/belak/x/slogx"
	"github.com/prometheus/client_golang/prometheus"
)

// resourceCollectorTimeout bounds the database queries for one scrape.
const resourceCollectorTimeout = 5 * time.Second

var (
	pluginChannelInfoDesc = prometheus.NewDesc("seabird_plugin_channel_info",
		"Every channel as plugins see it: a group, or a channel that isn't in one. Always 1.",
		[]string{"plugin_channel_id", "name", "grouped"}, nil)
	channelInfoDesc = prometheus.NewDesc("seabird_channel_info",
		"Every known channel, and the group it's in as plugin_channel_id, or its own ID if it isn't in one. Always 1.",
		[]string{"channel_id", "plugin_channel_id", "backend_id", "name"}, nil)
	backendInfoDesc = prometheus.NewDesc("seabird_backend_info",
		"Every known backend. Always 1.",
		[]string{"backend_id", "backend_type", "name"}, nil)
	backendConnectedDesc = prometheus.NewDesc("seabird_backend_connected",
		"Whether the backend is connected.",
		[]string{"backend_id"}, nil)
)

// resourceCollector describes the server's backends and channels, so queries
// can turn IDs into names. It reads the database for every scrape, since the
// group commands change it from another process.
type resourceCollector struct {
	server *Server
}

func (c *resourceCollector) Describe(descs chan<- *prometheus.Desc) {
	descs <- pluginChannelInfoDesc
	descs <- channelInfoDesc
	descs <- backendInfoDesc
	descs <- backendConnectedDesc
}

// Collect leaves out whatever it can't look up, so the rest of the metrics are
// still served.
func (c *resourceCollector) Collect(metrics chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), resourceCollectorTimeout)
	defer cancel()

	c.collectBackends(ctx, metrics)
	c.collectChannels(ctx, metrics)
}

func (c *resourceCollector) collectBackends(ctx context.Context, metrics chan<- prometheus.Metric) {
	backends, err := c.server.DB.ListBackends(ctx, true)
	if err != nil {
		c.warn(ctx, "failed to list backends for metrics", err)
		return
	}
	for _, backend := range backends {
		connected := 0.0
		if c.server.backends.get(backend.ID) != nil {
			connected = 1
		}
		c.send(ctx, metrics, backendConnectedDesc, connected, backend.ID)
		c.send(ctx, metrics, backendInfoDesc, 1,
			backend.ID, backend.Type, cmp.Or(backend.DisplayName, backend.Name))
	}
}

func (c *resourceCollector) collectChannels(ctx context.Context, metrics chan<- prometheus.Metric) {
	channels, err := c.server.DB.ListChannels(ctx, "", true)
	if err != nil {
		c.warn(ctx, "failed to list channels for metrics", err)
		return
	}
	for _, channel := range channels {
		// The external ID isn't used, since it can identify a user.
		name := cmp.Or(channel.DisplayName, channel.ID)
		c.send(ctx, metrics, channelInfoDesc, 1, channel.ID, channel.pluginID(), channel.BackendID, name)
		if channel.GroupID == nil {
			c.send(ctx, metrics, pluginChannelInfoDesc, 1, channel.ID, name, strconv.FormatBool(false))
		}
	}

	groups, err := c.server.DB.ListChannelGroups(ctx)
	if err != nil {
		c.warn(ctx, "failed to list channel groups for metrics", err)
		return
	}
	for _, group := range groups {
		c.send(ctx, metrics, pluginChannelInfoDesc, 1, group.ID, group.Name, strconv.FormatBool(true))
	}
}

// send reports a metric, or logs why it can't. Must functions would panic
// instead, which here would end the process.
func (c *resourceCollector) send(
	ctx context.Context, metrics chan<- prometheus.Metric, desc *prometheus.Desc, value float64, labels ...string,
) {
	for i := range labels {
		labels[i] = labelValue(labels[i])
	}
	metric, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	if err != nil {
		c.warn(ctx, "failed to build metric", err)
		return
	}
	metrics <- metric
}

func (c *resourceCollector) warn(ctx context.Context, message string, err error) {
	c.server.logger().WarnContext(ctx, message, slogx.Err(err))
}
