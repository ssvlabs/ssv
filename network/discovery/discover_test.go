package discovery

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/OffchainLabs/go-bitfield"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/enr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/network/records"
	"github.com/ssvlabs/ssv/observability"
	"github.com/ssvlabs/ssv/observability/log/fields"
)

// nodeWithRawDomainType returns a signed SSV node record whose domaintype
// entry holds the given bytes. CustomNode can't build it: it only takes a
// well-formed DomainType.
func nodeWithRawDomainType(t *testing.T, domainType []byte) *enode.Node {
	t.Helper()
	sk, err := crypto.GenerateKey()
	require.NoError(t, err)

	var record enr.Record
	record.Set(enr.WithEntry("ssv", true))
	record.Set(enr.IP(net.IPv4(127, 0, 0, 1)))
	record.Set(enr.UDP(12000))
	record.Set(enr.TCP(13000))
	record.Set(enr.WithEntry(records.KeyDomainType, domainType))
	subnetsVec := bitfield.NewBitvector128()
	subnetsVec.SetBitAt(1, true)
	record.Set(enr.WithEntry("subnets", &subnetsVec))
	require.NoError(t, enode.SignV4(&record, sk))

	node, err := enode.New(enode.V4ID{}, &record)
	require.NoError(t, err)
	return node
}

// nodeAt returns a signed SSV node record for key at ip, with sequence number seq.
func nodeAt(t *testing.T, key *ecdsa.PrivateKey, ip net.IP, seq uint64) *enode.Node {
	t.Helper()

	var record enr.Record
	record.SetSeq(seq)
	record.Set(enr.WithEntry("ssv", true))
	record.Set(enr.IP(ip))
	record.Set(enr.UDP(testPort))
	record.Set(enr.TCP(testTCPPort))
	record.Set(records.DomainTypeEntry{Key: records.KeyDomainType, DomainType: testNetConfig.DomainType})
	subnetsVec := bitfield.NewBitvector128()
	subnetsVec.SetBitAt(1, true)
	record.Set(enr.WithEntry("subnets", &subnetsVec))
	require.NoError(t, enode.SignV4(&record, key))

	node, err := enode.New(enode.V4ID{}, &record)
	require.NoError(t, err)
	return node
}

// newDiscoverTestService returns a service wired as NewDiscV5Service wires it,
// logging to logger and discovering through listener, but without a real
// discv5 listener: these tests don't need the network, and go-ethereum's table
// revalidation has a data race the race detector can report on a slow runner.
func newDiscoverTestService(t *testing.T, logger *zap.Logger, listener Listener) *DiscV5Service {
	t.Helper()
	dvs := newDiscV5Service(t.Context(), logger, testingDiscoveryOptions(t, testNetConfig.SSV))
	t.Cleanup(dvs.cancel)
	dvs.dv5Listener = listener
	return dvs
}

func TestCheckPeer_DomainTypeLength(t *testing.T) {
	dvs := newDiscoverTestService(t, zap.NewNop(), nil)

	for _, domainType := range [][]byte{nil, {0x01}, {0x01, 0x02}, {0x01, 0x02, 0x03}, {0x01, 0x02, 0x03, 0x04, 0x05}} {
		node := nodeWithRawDomainType(t, domainType)

		err := dvs.checkPeer(t.Context(), ToPeerEvent(node))

		var skipErr *peerSkipError
		require.ErrorAs(t, err, &skipErr, "len=%d", len(domainType))
		require.Equal(t, skipReasonInvalidDomainType, skipErr.reason, "len=%d", len(domainType))
		require.ErrorIs(t, err, records.ErrInvalidDomainTypeEntry, "len=%d", len(domainType))
	}
}

func TestDiscover_HandlerPanic(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	nodes := NewTestingNodes(t, 2)
	dvs := newDiscoverTestService(t, zap.New(core), NewMockListener(NewLocalNode(t), nodes))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var handled []*enode.Node
	dvs.discover(ctx, func(e PeerEvent) {
		if e.Node == nodes[0] {
			panic(errors.New("handler panic"))
		}
		handled = append(handled, e.Node)
		cancel()
	}, time.Millisecond)

	require.Equal(t, []*enode.Node{nodes[1]}, handled, "the node after the panicking one must still be handled")

	entries := logs.FilterMessage("recovered from panic while handling discovered node").All()
	require.Len(t, entries, 1)
	logged := entries[0].ContextMap()
	require.Equal(t, nodes[0].String(), logged[fields.FieldTargetNodeENR])
	require.Contains(t, logged["panic"], "handler panic")
	require.NotEmpty(t, logged["stack"])
}

func TestDiscover_FilterPanic(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	nodes := NewTestingNodes(t, 2)
	dvs := newDiscoverTestService(t, zap.New(core), NewMockListener(NewLocalNode(t), nodes))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	panickingFilter := func(n *enode.Node) bool {
		if n == nodes[0] {
			panic(errors.New("filter panic"))
		}
		return true
	}

	var handled []*enode.Node
	dvs.discover(ctx, func(e PeerEvent) {
		handled = append(handled, e.Node)
		cancel()
	}, time.Millisecond, panickingFilter)

	require.Equal(t, []*enode.Node{nodes[1]}, handled, "a node whose filter panicked must be dropped and the next one handled")

	entries := logs.FilterMessage("recovered from panic while filtering discovered node").All()
	require.Len(t, entries, 1)
	logged := entries[0].ContextMap()
	require.Equal(t, nodes[0].String(), logged[fields.FieldTargetNodeENR])
	require.Contains(t, logged["panic"], "filter panic")
}

func TestBootstrap_SkipsInvalidDomainType(t *testing.T) {
	invalid := nodeWithRawDomainType(t, []byte{0x01, 0x02})
	valid := NewTestingNode(t)
	dvs := newDiscoverTestService(t, zap.NewNop(), NewMockListener(NewLocalNode(t), []*enode.Node{invalid, valid}))

	handled := make(chan *enode.Node, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.NoError(t, dvs.Bootstrap(func(e PeerEvent) { handled <- e.Node }))
	}()

	select {
	case n := <-handled:
		require.Equal(t, valid, n)
	case <-done:
		t.Fatal("Bootstrap returned before handling the valid node")
	case <-time.After(5 * time.Second):
		t.Fatal("valid node was not handled")
	}

	dvs.cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Bootstrap did not return after context cancellation")
	}
	require.Empty(t, dvs.panicLogs, "the invalid record must be rejected by the decoder, not recovered by discover()")
}

// TestBootstrap_MovedPeerReplacesStaleAddress covers a peer that keeps its key but changes IP: whatever order its
// records are discovered in, the pool must end up with its newest record's address, not an unreachable older one.
func TestBootstrap_MovedPeerReplacesStaleAddress(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	oldRecord := nodeAt(t, key, net.IPv4(10, 0, 0, 1), 1)
	movedRecord := nodeAt(t, key, net.IPv4(10, 0, 0, 2), 2)
	movedBackRecord := nodeAt(t, key, net.IPv4(10, 0, 0, 1), 3)
	// Records are handled in order, so once the sentinel is handled, all the others have been too.
	sentinel := NewTestingNode(t)
	sentinelPeer, err := ToPeer(sentinel)
	require.NoError(t, err)

	tests := []struct {
		name    string
		records []*enode.Node
		newest  *enode.Node
	}{
		{name: "old record first", records: []*enode.Node{oldRecord, movedRecord, sentinel}, newest: movedRecord},
		{name: "new record first", records: []*enode.Node{movedRecord, oldRecord, sentinel}, newest: movedRecord},
		{
			// The newer record at the pooled address must update the entry's sequence number, or the older record
			// at the other address replaces the entry.
			name:    "moved back, then an older record at the address it left",
			records: []*enode.Node{oldRecord, movedBackRecord, movedRecord, sentinel},
			newest:  movedBackRecord,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dvs := newDiscoverTestService(t, zap.NewNop(), NewMockListener(NewLocalNode(t), tt.records))

			sentinelHandled := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				// Adds every peer it's handed to the pool. p2p's addDiscoveredPeer also compares the records it stores,
				// which doesn't change the outcome here, as each record is stored before the next one is checked.
				assert.NoError(t, dvs.Bootstrap(func(e PeerEvent) {
					dvs.discoveredPeersPool.Set(e.AddrInfo.ID, DiscoveredPeer{AddrInfo: e.AddrInfo, Seq: e.Node.Seq()})
					if e.AddrInfo.ID == sentinelPeer.ID {
						close(sentinelHandled)
					}
				}))
			}()

			select {
			case <-sentinelHandled:
			case <-done:
				t.Fatal("Bootstrap returned before handling the sentinel")
			case <-time.After(5 * time.Second):
				t.Fatal("sentinel was not handled")
			}

			dvs.cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("Bootstrap did not return after context cancellation")
			}

			newest, err := ToPeer(tt.newest)
			require.NoError(t, err)
			pooled, ok := dvs.discoveredPeersPool.Get(newest.ID)
			require.True(t, ok)
			require.Equal(t, fmt.Sprint(newest.Addrs), fmt.Sprint(pooled.Addrs), "the pool must hold the newest record's address")
			require.Equal(t, tt.newest.Seq(), pooled.Seq)
		})
	}
}

func TestReportRecoveredPanic_RateLimited(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	dvs := newDiscoverTestService(t, zap.New(core), nil)
	node := NewTestingNode(t)
	skippedBefore := peersSkipped(t, skipReasonFilterPanic)

	for range 3 {
		dvs.reportRecoveredPanic(t.Context(), skipReasonFilterPanic, "recovered", node, "boom")
	}
	require.Len(t, logs.All(), 1, "panics within panicLogInterval of a logged one with the same skip reason must not be logged")

	// Each skip reason has its own limit and count, so a handler panic is logged
	// right after a filter panic and doesn't count the filter panics skipped.
	dvs.reportRecoveredPanic(t.Context(), skipReasonHandlerPanic, "recovered", node, "boom")
	entries := logs.All()
	require.Len(t, entries, 2, "a panic with another skip reason must be logged")
	require.EqualValues(t, 0, entries[1].ContextMap()["panics_not_logged"])

	// Once panicLogInterval has passed, the next panic is logged with the count of those skipped.
	filterLog := dvs.panicLogs[skipReasonFilterPanic]
	filterLog.lastLog = filterLog.lastLog.Add(-panicLogInterval)
	dvs.reportRecoveredPanic(t.Context(), skipReasonFilterPanic, "recovered", node, "boom")
	entries = logs.All()
	require.Len(t, entries, 3)
	require.EqualValues(t, 2, entries[2].ContextMap()["panics_not_logged"])

	// That log reset the count, so the next interval's log has nothing skipped to report.
	filterLog.lastLog = filterLog.lastLog.Add(-panicLogInterval)
	dvs.reportRecoveredPanic(t.Context(), skipReasonFilterPanic, "recovered", node, "boom")
	entries = logs.All()
	require.Len(t, entries, 4)
	require.EqualValues(t, 0, entries[3].ContextMap()["panics_not_logged"])

	// Every panic counts as a skipped peer, logged or not.
	require.EqualValues(t, 5, peersSkipped(t, skipReasonFilterPanic)-skippedBefore)
}

func TestReportRecoveredPanic_StructLiteralService(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	// Several tests build a DiscV5Service as a struct literal, with no rate-limit
	// state, and a panic in reportRecoveredPanic would escape its recover.
	dvs := &DiscV5Service{logger: zap.New(core)}

	require.NotPanics(t, func() {
		dvs.reportRecoveredPanic(t.Context(), skipReasonFilterPanic, "recovered", NewTestingNode(t), "boom")
	})
	require.Len(t, logs.All(), 1)
}

// peersSkipped returns the package-global skipped-peers counter's total for
// reason, read via pkgTestMetricReader; 0 if no peer was skipped for it yet.
func peersSkipped(t *testing.T, reason skipReason) int64 {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, pkgTestMetricReader.Collect(t.Context(), &rm))

	reasonKey := peerSkipReasonAttribute(reason).Key
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != observability.InstrumentName(observabilityNamespace, "peers.skipped") {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok, "expected Sum[int64], got %T", m.Data)
			for _, dp := range sum.DataPoints {
				if v, ok := dp.Attributes.Value(reasonKey); ok && v.AsString() == string(reason) {
					return dp.Value
				}
			}
		}
	}
	return 0
}
