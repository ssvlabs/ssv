package topics

import (
	"crypto/sha256"
	"encoding/binary"
	"time"

	"github.com/cespare/xxhash/v2"
	ps_pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/ssvlabs/ssv/networkconfig"
)

const (
	// MsgIDEmptyMessage is the msg_id for empty messages
	MsgIDEmptyMessage = "invalid:empty"
	// MsgIDBadPeerID is the v1 msg_id for messages without a parseable From. v2 doesn't use it.
	MsgIDBadPeerID = "invalid:peer_id_error"

	// MsgIDV2Tag is the domain tag at the start of the v2 msg_id preimage (see MsgIDV2).
	MsgIDV2Tag = "SSV_GOSSIP_MSG_ID_V2"
	// MsgIDV2Len is the length of a v2 msg_id in bytes: the first 20 bytes of a SHA-256 digest.
	MsgIDV2Len = 20

	// msgIDV1Len is the length of a v1 msg_id in bytes: an xxhash64 digest, zero-padded.
	msgIDV1Len = 12
)

// NewPubsubMsgIDFn returns gossipsub's message-id function for the network: the msg_id of a pubsub
// message from its content. It keeps no state: From is not authenticated (StrictNoSign), so the id
// depends on the content only.
//
// Two ids are defined:
//   - v1 (MsgIDV1): xxhash64 of the data, as every node computed it before the Glamsterdam fork.
//   - v2 (MsgIDV2): a truncated SHA-256 over a domain tag, the topic and the data, modeled on the
//     Ethereum consensus layer's message id.
//
// The node's wall-clock epoch (networkconfig.Network.GossipMsgIDV2) picks the id: v1 before the
// Glamsterdam fork epoch, v2 from it on, v1 forever while the fork is unscheduled. Gossip carries no
// block to key on, so the switch is by clock, like the Boole domain switch.
//
// Special ids:
//   - MsgIDEmptyMessage for empty data, on both sides of the fork. No valid message is empty, so
//     nothing valid can share that id.
//   - MsgIDBadPeerID when From is not a parseable peer ID, under v1 only: every such message shares
//     that id. v1 keeps it because nodes must agree on every msg_id. v2 ignores From, which is not in
//     its preimage, so such a message gets the id of its content like any other.
//
// Fork transition (go-libp2p-pubsub v0.15.0):
//   - pubsub's seen check, validation, mcache and scoring take a received copy's id from
//     msgIDGenerator.ID, which computes it once and caches it on the *Message (midgen.go), so there
//     one copy keeps one id, even if the fork starts while it is being validated. A copy received
//     before the fork is kept in the seen cache and mcache under its v1 id for their lifetimes.
//     The event tracer (PubSubTrace) is the exception: it calls RawID for every message of every
//     received, sent and dropped RPC (trace.go traceRPCMeta), which recomputes the id by the clock
//     at that moment. Around the fork its RPC events can therefore show a v2 id for a message whose
//     deliver and duplicate events, and seen-cache entry, have the v1 id, and with tracing on every
//     message is hashed again per RPC it is part of.
//   - A message seen under v1 just before the fork that arrives again after it gets a v2 id the seen
//     cache doesn't hold, so it is validated again. SSV message validation deduplicates by content
//     per signer, slot and round (ErrDuplicatedMessage and the per-type limits), as it must for
//     copies older than the seen TTL anyway: it ignores the copy from another peer. From the same
//     peer it would reject it, which costs that peer an invalid delivery (P4), and around the fork
//     a peer does send it twice: a receiver whose clock is behind the sender's gets the
//     message by IWANT under its v1 id and, once past the fork itself, asks again for the v2 id the
//     sender keeps advertising. Message validation therefore ignores same-peer duplicates for the
//     fork epoch, by the node's own clock (validation.MessageValidator, the fork grace).
//   - IHAVE/IWANT between nodes whose ids disagree asks for messages the asker already has and never
//     fulfills the IWANT promise, which counts as a broken promise (P7) against the advertiser. Ids
//     disagree between nodes whose clocks straddle the boundary, with a node without the fork, and,
//     with clocks in sync, for a message received just before the fork: it stays in the mcache
//     under its v1 id and is advertised for up to 4 heartbeats after it, at most about 4 promises
//     per pair, under the penalty's threshold. IDONTWANT carries ids too, so a mismatch there only
//     costs the bandwidth it was meant to save. Full messages carry no id: the receiver computes
//     its own.
//   - A node without the fork is not disconnected. It is pruned from the meshes of upgraded peers on
//     the links where gossip runs (about 8 broken promises take its score below zero), and gossip
//     with it stops once its score is below the gossip threshold, which also stops new promises, so
//     the behavior penalty alone does not reach the graylist threshold. Links where both sides are
//     mesh peers on every shared topic carry no IHAVE and can survive, so how cut off it is depends
//     on the topology.
func NewPubsubMsgIDFn(netCfg *networkconfig.Network) func(*ps_pb.Message) string {
	return newPubsubMsgIDFn(netCfg, time.Now)
}

func newPubsubMsgIDFn(netCfg *networkconfig.Network, now func() time.Time) func(*ps_pb.Message) string {
	if !netCfg.GlamsterdamForkScheduled() {
		return func(pMsg *ps_pb.Message) string {
			return pubsubMsgID(pMsg, false)
		}
	}
	return func(pMsg *ps_pb.Message) string {
		return pubsubMsgID(pMsg, netCfg.GossipMsgIDV2AtTime(now()))
	}
}

// PublishMsgID returns the msg_id this node's gossipsub assigns right now to data it publishes on
// topic (the full pubsub topic name); its own From is always a valid peer ID. The broadcast path logs
// it so a log line can be matched to what receivers and the pubsub tracer see. A receiver computes the
// id by its own clock, so within clock skew of the fork epoch the two can differ.
func PublishMsgID(netCfg *networkconfig.Network, topic string, data []byte) string {
	if len(data) == 0 {
		return MsgIDEmptyMessage
	}
	return contentMsgID(topic, data, netCfg.GossipMsgIDV2())
}

func pubsubMsgID(pMsg *ps_pb.Message, v2 bool) string {
	data := pMsg.GetData()
	if len(data) == 0 {
		return MsgIDEmptyMessage
	}
	if v2 {
		// From is not in the v2 preimage: a copy without a parseable From gets the same id as a copy
		// with one.
		return MsgIDV2(pMsg.GetTopic(), data)
	}
	if _, err := peer.IDFromBytes(pMsg.GetFrom()); err != nil {
		return MsgIDBadPeerID
	}
	return MsgIDV1(data)
}

func contentMsgID(topic string, data []byte, v2 bool) string {
	if v2 {
		return MsgIDV2(topic, data)
	}
	return MsgIDV1(data)
}

// MsgIDV1 is the gossipsub message-id before the Glamsterdam fork for a raw, non-empty pubsub payload
// with a valid From: xxhash64 of the payload, little-endian, zero-padded to 12 bytes. It returns "" for
// an empty payload.
//
// We hash the full SignedSSVMessage, not just its body. Under the Alan message structure the body
// can be byte-identical across a committee's operators — e.g. same-view prepare/commit messages, or
// a decided vs. a plain commit — so a body-only id would alias their distinct messages onto a single
// id. gossipsub marks an id "seen" before our validators run and silently drops later duplicates, so
// that aliasing would censor all but the first operator's message to arrive and deadlock consensus.
// Hashing the full message — which includes each operator's RSA signatures — keeps every message's id
// distinct; as a side benefit the ids also become unpredictable to an observer, avoiding seen-cache
// shadowing.
func MsgIDV1(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	var b [msgIDV1Len]byte
	binary.LittleEndian.PutUint64(b[:], xxhash.Sum64(data))
	return string(b[:])
}

// MsgIDV2 is the gossipsub message-id from the Glamsterdam fork on, for a non-empty payload, whatever
// its From:
//
//	SHA-256(MsgIDV2Tag || uint64_le(len(topic)) || topic || data)[:20]
//
// returned as the 20 raw bytes. topic is the full pubsub topic name (pb.Message.Topic). The length
// prefix makes the topic/data boundary unambiguous.
func MsgIDV2(topic string, data []byte) string {
	var topicLen [8]byte
	binary.LittleEndian.PutUint64(topicLen[:], uint64(len(topic)))
	h := sha256.New()
	_, _ = h.Write([]byte(MsgIDV2Tag))
	_, _ = h.Write(topicLen[:])
	_, _ = h.Write([]byte(topic))
	_, _ = h.Write(data)
	var sum [sha256.Size]byte
	return string(h.Sum(sum[:0])[:MsgIDV2Len])
}
