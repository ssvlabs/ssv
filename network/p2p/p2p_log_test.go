package p2pv1

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/utils/ttl"
)

func peerIDFromByte(t *testing.T, b byte) peer.ID {
	t.Helper()
	id, err := peer.IDFromBytes(append([]byte{0x12, 0x20}, bytes.Repeat([]byte{b}, 32)...))
	require.NoError(t, err)
	return id
}

// The trimmed peers are logged as a list of peer IDs. An iterator in that field cannot be
// encoded into JSON, which leaves the log line without the peer list.
func TestLogTrimmedPeers(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	n := &p2pNetwork{
		logger:          zap.New(core),
		trimmedRecently: ttl.New[peer.ID, struct{}](t.Context(), time.Minute, time.Minute),
	}
	first := peerIDFromByte(t, 0x01)
	second := peerIDFromByte(t, 0x02)

	n.logTrimmedPeers(3, 1, 2, 0, false, map[peer.ID]struct{}{second: {}, first: {}})

	entries := logs.FilterMessage("trimmed peers").All()
	require.Len(t, entries, 1)
	encoder := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
	buf, err := encoder.EncodeEntry(entries[0].Entry, entries[0].Context)
	require.NoError(t, err)
	defer buf.Free()

	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	require.Equal(t, []any{first.String(), second.String()}, line["trimmed_peers"])
	require.NotContains(t, line, "trimmed_peersError")
}
