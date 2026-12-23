package p2pv1

import (
	"context"
	"testing"

	"github.com/libp2p/go-libp2p/core/host"
	p2pnet "github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/observability"
)

type mockPeerHost struct {
	host.Host
	id        peer.ID
	net       p2pnet.Network
	onConnect func(peer.AddrInfo)
}

func (h mockPeerHost) ID() peer.ID             { return h.id }
func (h mockPeerHost) Network() p2pnet.Network { return h.net }
func (h mockPeerHost) Connect(_ context.Context, pi peer.AddrInfo) error {
	if h.onConnect != nil {
		h.onConnect(pi)
	}
	return nil
}

type mockPeerNet struct {
	p2pnet.Network
	peers []peer.ID
	conns []p2pnet.Conn
}

func (n mockPeerNet) Peers() []peer.ID     { return n.peers }
func (n mockPeerNet) Conns() []p2pnet.Conn { return n.conns }

type mockConn struct {
	p2pnet.Conn
	dir p2pnet.Direction
}

func (c mockConn) Stat() p2pnet.ConnStats {
	return p2pnet.ConnStats{Stats: p2pnet.Stats{Direction: c.dir}}
}

func TestRecordPeerCount(t *testing.T) {
	peerA := peer.ID("peer-a")
	peerB := peer.ID("peer-b")

	tests := []struct {
		name         string
		peers        []peer.ID
		conns        []p2pnet.Conn
		wantPeers    int64
		wantInbound  int64
		wantOutbound int64
	}{
		{
			name:         "zero connected peers",
			peers:        nil,
			conns:        nil,
			wantPeers:    0,
			wantInbound:  0,
			wantOutbound: 0,
		},
		{
			name:  "one peer with both inbound and outbound connections",
			peers: []peer.ID{peerA},
			conns: []p2pnet.Conn{
				mockConn{dir: p2pnet.DirInbound},
				mockConn{dir: p2pnet.DirOutbound},
			},
			wantPeers:    1,
			wantInbound:  1,
			wantOutbound: 1,
		},
		{
			name:  "multiple peers with duplicate connections",
			peers: []peer.ID{peerA, peerB},
			conns: []p2pnet.Conn{
				mockConn{dir: p2pnet.DirInbound},
				mockConn{dir: p2pnet.DirOutbound},
				mockConn{dir: p2pnet.DirInbound},
			},
			wantPeers:    2,
			wantInbound:  2,
			wantOutbound: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			logger := zap.New(core)

			h := mockPeerHost{
				net: mockPeerNet{
					peers: tt.peers,
					conns: tt.conns,
				},
			}

			recordPeerCount(t.Context(), logger, h)()

			entries := logs.FilterMessage("connected peers status").All()
			require.Len(t, entries, 1)
			fieldsMap := entries[0].ContextMap()
			require.Equal(t, tt.wantPeers, fieldsMap["peers_total"])
			require.Equal(t, tt.wantInbound, fieldsMap["connections_inbound"])
			require.Equal(t, tt.wantOutbound, fieldsMap["connections_outbound"])

			var rm metricdata.ResourceMetrics
			require.NoError(t, pkgTestMetricReader.Collect(t.Context(), &rm))

			peersVal, ok := readInt64Gauge(t, rm, observability.InstrumentName(observabilityNamespace, "peers.connected"))
			require.True(t, ok, "peersConnectedGauge should be recorded")
			require.Equal(t, tt.wantPeers, peersVal)

			inVal, ok := readInt64Gauge(t, rm, observability.InstrumentName(observabilityNamespace, "connections.active"),
				observability.NetworkDirectionAttribute(p2pnet.DirInbound))
			require.True(t, ok, "inbound connectionsGauge should be recorded")
			require.Equal(t, tt.wantInbound, inVal)

			outVal, ok := readInt64Gauge(t, rm, observability.InstrumentName(observabilityNamespace, "connections.active"),
				observability.NetworkDirectionAttribute(p2pnet.DirOutbound))
			require.True(t, ok, "outbound connectionsGauge should be recorded")
			require.Equal(t, tt.wantOutbound, outVal)
		})
	}
}

func readInt64Gauge(t *testing.T, rm metricdata.ResourceMetrics, name string, wantAttrs ...attribute.KeyValue) (int64, bool) {
	t.Helper()

	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			gauge, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "expected Gauge[int64] for %s, got %T", name, m.Data)
			for _, dp := range gauge.DataPoints {
				if hasAllAttrs(dp.Attributes, wantAttrs...) {
					return dp.Value, true
				}
			}
		}
	}
	return 0, false
}

func hasAllAttrs(set attribute.Set, want ...attribute.KeyValue) bool {
	for _, kv := range want {
		val, ok := set.Value(kv.Key)
		if !ok || val != kv.Value {
			return false
		}
	}
	return true
}
