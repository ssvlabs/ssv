package topics

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	ps_pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/ssvlabs/ssv/networkconfig"
)

func randomPeerID(t testing.TB) []byte {
	id := make([]byte, 34)
	id[0], id[1] = 0x00, 32 // identity multihash with a 32-byte digest
	_, _ = rand.Read(id[2:])
	_, err := peer.IDFromBytes(id)
	require.NoError(t, err)
	return id
}

const goldenPeer = "12D3KooWJ7Y9Yx2ZpSiCxGWmBJXkQ1pDD5BqzLhSzrzmF8Es5Jtm"

func goldenFrom(t testing.TB) []byte {
	pid, err := peer.Decode(goldenPeer)
	require.NoError(t, err)
	return []byte(pid)
}

func counting(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

// glamsterdamNetwork returns a copy of the test network with the Glamsterdam fork at the given epoch
// (nil: unscheduled) and genesis at a fixed time, so tests can place a clock exactly.
func glamsterdamNetwork(fork *phase0.Epoch) *networkconfig.Network {
	beacon := *networkconfig.TestNetwork.Beacon
	beacon.GenesisTime = time.Unix(1_700_000_000, 0)
	ssv := *networkconfig.TestNetwork.SSV
	ssv.ChainID = 1
	ssv.Forks.Glamsterdam = nil
	if fork != nil {
		ssv.Forks.Glamsterdam = &networkconfig.GlamsterdamFork{Epoch: *fork}
	}
	return &networkconfig.Network{Beacon: &beacon, SSV: &ssv}
}

func epochPtr(e phase0.Epoch) *phase0.Epoch { return &e }

// v1MsgIDFn is the message-id function of a network without the fork: v1 forever.
func v1MsgIDFn() func(*ps_pb.Message) string {
	return NewPubsubMsgIDFn(glamsterdamNetwork(nil))
}

// the msg_id is the same for any two valid From values, on both sides of the fork.
func TestMsgIDIgnoresFrom(t *testing.T) {
	data := []byte("payload")
	for _, v2 := range []bool{false, true} {
		require.Equal(t,
			pubsubMsgID(&ps_pb.Message{Data: data, From: randomPeerID(t)}, v2),
			pubsubMsgID(&ps_pb.Message{Data: data, From: randomPeerID(t)}, v2),
		)
	}
}

// v1 is byte for byte the id every node computed before this change. Topic and Seqno are set because
// the v1 id never depended on them.
// The first golden value was computed with the old msg-id handler on 52a63c02, the others before v2
// was added.
func TestMsgIDV1Golden(t *testing.T) {
	topic := "ssv.v2.42"
	for _, tc := range []struct {
		data []byte
		want string
	}{
		{[]byte("ssv msg-id golden payload"), "a38a671605aade2900000000"},
		{[]byte("a"), "5b6e8ca9f1c44ed200000000"},
		{[]byte("payload"), "5c2c22733b450f3d00000000"},
		{counting(4096), "a4f66a18be646e0f00000000"},
	} {
		msg := &ps_pb.Message{Data: tc.data, From: goldenFrom(t), Seqno: []byte{1, 2, 3, 4, 5, 6, 7, 8}, Topic: &topic}
		require.Equal(t, tc.want, hex.EncodeToString([]byte(v1MsgIDFn()(msg))))
		require.Equal(t, tc.want, hex.EncodeToString([]byte(pubsubMsgID(msg, false))))
		require.Equal(t, tc.want, hex.EncodeToString([]byte(MsgIDV1(tc.data))))
	}
	require.Empty(t, MsgIDV1(nil))
	// The special ids, as pinned before v2 was added.
	require.Equal(t, "696e76616c69643a656d707479", hex.EncodeToString([]byte(v1MsgIDFn()(&ps_pb.Message{From: goldenFrom(t)}))))
	require.Equal(t, "696e76616c69643a706565725f69645f6572726f72", hex.EncodeToString([]byte(v1MsgIDFn()(&ps_pb.Message{Data: []byte("payload"), From: []byte("x")}))))
}

// expectedV2 builds the v2 id from its documented preimage, independently of MsgIDV2.
func expectedV2(topic string, data []byte) string {
	var pre bytes.Buffer
	pre.WriteString("SSV_GOSSIP_MSG_ID_V2")
	var l [8]byte
	binary.LittleEndian.PutUint64(l[:], uint64(len(topic)))
	pre.Write(l[:])
	pre.WriteString(topic)
	pre.Write(data)
	sum := sha256.Sum256(pre.Bytes())
	return string(sum[:20])
}

// Test vectors for other implementations (Anchor). They were cross-checked with Python's hashlib:
//
//	sha256(b"SSV_GOSSIP_MSG_ID_V2" + struct.pack("<Q", len(topic)) + topic + data).digest()[:20]
func TestMsgIDV2Vectors(t *testing.T) {
	require.Equal(t, "SSV_GOSSIP_MSG_ID_V2", MsgIDV2Tag)
	for _, tc := range []struct {
		topic string
		data  []byte
		want  string
	}{
		{"ssv.v2.42", []byte("ssv msg-id golden payload"), "59b035414a95783d55f13846b194abaecc79f595"},
		{"/ssv/mainnet/boole/42", []byte("ssv msg-id golden payload"), "204b68eac3bc338a54cd42f8c2659212ef3f7730"},
		{"/ssv/hoodi/boole/127", bytes.Repeat(counting(256), 4), "e4c8fe13463a818eb9188599a111f9387937c585"},
		{"", []byte("x"), "d7da690c262d54a3ec4f800bcbafeba96a5b1317"},
	} {
		got := MsgIDV2(tc.topic, tc.data)
		require.Len(t, got, MsgIDV2Len)
		require.Equal(t, tc.want, hex.EncodeToString([]byte(got)), "topic %q", tc.topic)
		require.Equal(t, expectedV2(tc.topic, tc.data), got)
	}
}

func TestMsgIDV2Properties(t *testing.T) {
	data := counting(300)
	topic := "/ssv/mainnet/boole/7"

	// Deterministic, also with a long topic.
	long := string(bytes.Repeat([]byte("t"), 4*256))
	for range 3 {
		require.Equal(t, expectedV2(topic, data), MsgIDV2(topic, data))
		require.Equal(t, expectedV2(long, data), MsgIDV2(long, data))
	}
	for _, n := range []int{0, 1, 31, 32, 63, 64, 65, 1 << 20} {
		d := counting(n)
		require.Equal(t, expectedV2(topic, d), MsgIDV2(topic, d), "len %d", n)
		require.Len(t, MsgIDV2(topic, d), MsgIDV2Len)
	}

	require.NotEqual(t, MsgIDV2(topic, data), MsgIDV2("/ssv/mainnet/boole/8", data), "topic is bound")
	require.NotEqual(t, MsgIDV2(topic, data), MsgIDV2(topic, counting(301)), "data is bound")
	flipped := bytes.Clone(data)
	flipped[150] ^= 1
	require.NotEqual(t, MsgIDV2(topic, data), MsgIDV2(topic, flipped))

	// The length prefix keeps the topic/data boundary unambiguous.
	require.NotEqual(t, MsgIDV2("ab", []byte("c")), MsgIDV2("a", []byte("bc")))
	require.NotEqual(t, MsgIDV2("", []byte("abc")), MsgIDV2("abc", nil))

	// v1 ignores the topic; v2 differs from v1 for the same message.
	msg := func(topic string) *ps_pb.Message {
		return &ps_pb.Message{Data: data, From: goldenFrom(t), Topic: &topic}
	}
	require.Equal(t, pubsubMsgID(msg("a"), false), pubsubMsgID(msg("b"), false))
	require.NotEqual(t, pubsubMsgID(msg("a"), true), pubsubMsgID(msg("b"), true))
	require.Equal(t, MsgIDV2("a", data), pubsubMsgID(msg("a"), true))
	require.NotEqual(t, pubsubMsgID(msg("a"), false), pubsubMsgID(msg("a"), true))
}

// empty messages keep their sentinel msg_id on both sides of the fork.
func TestMsgIDEmpty(t *testing.T) {
	for _, v2 := range []bool{false, true} {
		require.Equal(t, MsgIDEmptyMessage, pubsubMsgID(nil, v2))
		require.Equal(t, MsgIDEmptyMessage, pubsubMsgID(&ps_pb.Message{}, v2))
		require.Equal(t, MsgIDEmptyMessage, pubsubMsgID(&ps_pb.Message{Data: []byte{}, From: randomPeerID(t)}, v2))
	}
	post := glamsterdamNetwork(epochPtr(0))
	require.Equal(t, MsgIDEmptyMessage, PublishMsgID(post, "t", nil))
}

// Under v1 a missing or malformed From gets the shared msg_id, as every node computes it before the
// fork. v2 ignores From: the id is the content's, the same as for a copy with a valid From.
func TestMsgIDBadFrom(t *testing.T) {
	data := []byte("payload")
	topic := "ssv.v2.1"
	require.Equal(t, "invalid:peer_id_error", MsgIDBadPeerID)

	withFrom := &ps_pb.Message{Data: data, Topic: &topic, From: randomPeerID(t)}
	badFroms := []*ps_pb.Message{
		{Data: data, Topic: &topic},
		{Data: data, Topic: &topic, From: []byte("not a peer id")},
	}
	for _, msg := range badFroms {
		require.Equal(t, MsgIDBadPeerID, pubsubMsgID(msg, false))
		require.Equal(t, MsgIDV2(topic, data), pubsubMsgID(msg, true))
	}
	require.Equal(t, MsgIDV1(data), pubsubMsgID(withFrom, false))
	require.Equal(t, MsgIDV2(topic, data), pubsubMsgID(withFrom, true))
}

// The fork gate: v1 before the Glamsterdam epoch and while it is unscheduled, v2 from its first
// instant on, with the clock placed exactly.
func TestPubsubMsgIDForkGate(t *testing.T) {
	topic := "/ssv/mainnet/boole/3"
	data := []byte("fork gate payload")
	msg := &ps_pb.Message{Data: data, From: goldenFrom(t), Topic: &topic}
	v1, v2 := MsgIDV1(data), MsgIDV2(topic, data)

	net := glamsterdamNetwork(epochPtr(10))
	start := net.EpochStartTime(10)
	at := func(now time.Time) string {
		return newPubsubMsgIDFn(net, func() time.Time { return now })(msg)
	}
	require.Equal(t, v1, at(net.GenesisTime.Add(-time.Hour)), "before genesis")
	require.Equal(t, v1, at(net.GenesisTime))
	require.Equal(t, v1, at(start.Add(-time.Nanosecond)), "last instant before the fork")
	require.Equal(t, v2, at(start), "first instant of the fork epoch")
	require.Equal(t, v2, at(start.Add(net.EpochDuration()*1000)))

	// One function switches as its clock moves, like a running node's.
	now := start.Add(-time.Second)
	fn := newPubsubMsgIDFn(net, func() time.Time { return now })
	require.Equal(t, v1, fn(msg))
	now = start
	require.Equal(t, v2, fn(msg))

	// Real clock: fork in the future, in the past, unscheduled.
	future := glamsterdamNetwork(nil)
	future.SSV.Forks.Glamsterdam = &networkconfig.GlamsterdamFork{Epoch: future.EstimatedCurrentEpoch() + 1000}
	require.Equal(t, v1, NewPubsubMsgIDFn(future)(msg))
	require.Equal(t, v1, PublishMsgID(future, topic, data))
	past := glamsterdamNetwork(epochPtr(1))
	require.Equal(t, v2, NewPubsubMsgIDFn(past)(msg))
	require.Equal(t, v2, PublishMsgID(past, topic, data))
	unscheduled := glamsterdamNetwork(nil)
	require.Equal(t, v1, NewPubsubMsgIDFn(unscheduled)(msg))
	require.Equal(t, v1, newPubsubMsgIDFn(unscheduled, func() time.Time { return start.Add(1e6 * time.Hour) })(msg))
	require.Equal(t, v1, PublishMsgID(unscheduled, topic, data))
}

// 60,000 copies of one payload with distinct From values.
// No assertion: wall-clock limits flake in CI.
func BenchmarkMsgIDVaryingFrom(b *testing.B) {
	data := make([]byte, 1024)
	_, _ = rand.Read(data)
	msgs := make([]*ps_pb.Message, 60000)
	for i := range msgs {
		msgs[i] = &ps_pb.Message{Data: data, From: randomPeerID(b)}
	}
	fn := v1MsgIDFn()
	want := fn(msgs[0])
	b.ResetTimer()
	for range b.N {
		for _, m := range msgs {
			if fn(m) != want {
				b.Fatal("msg_id depends on From")
			}
		}
	}
}

func BenchmarkMsgID(b *testing.B) {
	topic := "/ssv/mainnet/boole/127"
	for _, n := range []int{200, 1 << 10, 8 << 10, 1 << 20} {
		data := make([]byte, n)
		_, _ = rand.Read(data)
		b.Run(fmt.Sprintf("V1/%d", n), func(b *testing.B) {
			b.SetBytes(int64(n))
			b.ReportAllocs()
			for range b.N {
				_ = MsgIDV1(data)
			}
		})
		b.Run(fmt.Sprintf("V2/%d", n), func(b *testing.B) {
			b.SetBytes(int64(n))
			b.ReportAllocs()
			for range b.N {
				_ = MsgIDV2(topic, data)
			}
		})
	}
	// The whole function as gossipsub calls it after the fork, including the clock read.
	msg := &ps_pb.Message{Data: make([]byte, 1<<10), From: randomPeerID(b), Topic: &topic}
	fn := NewPubsubMsgIDFn(glamsterdamNetwork(epochPtr(0)))
	b.Run("PubsubMsgIDFn/post-fork/1024", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_ = fn(msg)
		}
	})
}
