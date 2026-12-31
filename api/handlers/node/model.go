package node

import (
	"encoding/json"
	"fmt"

	"github.com/libp2p/go-libp2p/core/peer"
)

const (
	healthyPeerCount = 20
	healthyInbounds  = 4
)

// TopicsResponse represents the response from the node topics endpoint.
type TopicsResponse struct {
	// AllPeers lists the IDs of all connected peers.
	AllPeers []peer.ID `json:"all_peers" swaggertype:"array,string"`
	// PeersByTopic lists the peers in each topic the node is subscribed to.
	PeersByTopic []TopicPeers `json:"peers_by_topic"`
}

// TopicPeers lists the peers in a topic.
type TopicPeers struct {
	// TopicName is the name of the pubsub topic.
	TopicName string `json:"topic" example:"ssv.v2.42"`
	// Peers lists the IDs of the peers in the topic.
	Peers []peer.ID `json:"peers" swaggertype:"array,string"`
}

// Connection describes an open connection to a peer.
type Connection struct {
	// Address is the peer's multiaddress on this connection.
	Address string `json:"address" example:"/ip4/203.0.113.10/tcp/13001"`
	// Direction is Inbound if the peer opened the connection, Outbound if the node did.
	Direction string `json:"direction" example:"Inbound" enums:"Unknown,Inbound,Outbound"`
}

// Peer describes a peer the node is connected to.
type Peer struct {
	// ID is the peer's libp2p peer ID.
	ID peer.ID `json:"id" swaggertype:"string" example:"16Uiu2HAmH9JrTKfYWKB9ewbbE5xRCRrLRkwrNywvMqMk8vo5vqU2"`
	// Addresses lists the peer's known multiaddresses.
	Addresses []string `json:"addresses" example:"/ip4/203.0.113.10/tcp/13001"`
	// Connections lists the open connections to the peer.
	Connections []Connection `json:"connections"`
	// Connectedness is the state of the connection to the peer.
	Connectedness string `json:"connectedness" example:"Connected" enums:"NotConnected,Connected,CanConnect,CannotConnect,Limited"`
	// SubnetsHex is a bitmap of the subnets the peer is subscribed to (hex).
	SubnetsHex string `json:"subnets" format:"hex" example:"ffffffffffffffffffffffffffffffff"`
	// Version is the peer's node version, empty if unknown.
	Version string `json:"version" example:"v2.4.0"`
}

// IdentityResponse represents the response from the node identity endpoint.
type IdentityResponse struct {
	// PeerID is the node's libp2p peer ID.
	PeerID peer.ID `json:"peer_id" swaggertype:"string" example:"16Uiu2HAmH9JrTKfYWKB9ewbbE5xRCRrLRkwrNywvMqMk8vo5vqU2"`
	// Addresses lists the multiaddresses the node listens on.
	Addresses []string `json:"addresses" example:"/ip4/0.0.0.0/tcp/13001"`
	// Subnets is a bitmap of the subnets the node is subscribed to (hex).
	Subnets string `json:"subnets" format:"hex" example:"ffffffffffffffffffffffffffffffff"`
	// Version is the node's version.
	Version string `json:"version" example:"v2.4.0"`
}

type healthStatus struct{ err error }

func (h healthStatus) MarshalJSON() ([]byte, error) {
	if h.err == nil {
		return json.Marshal("good")
	}
	return json.Marshal(fmt.Sprintf("bad: %s", h.err.Error()))
}

// HealthResponse represents the response from the node health endpoint.
type HealthResponse struct {
	// P2P is good if the node has enough peers and enough inbound connections.
	P2P healthStatus `json:"p2p" swaggertype:"string" example:"bad: not enough connected peers"`
	// BeaconNode is good if at least one beacon node is healthy.
	BeaconNode healthStatus `json:"beacon_node" swaggertype:"string" example:"good"`
	// ExecutionNode is good if at least one execution node is healthy.
	ExecutionNode healthStatus `json:"execution_node" swaggertype:"string" example:"good"`
	// EventSyncer is good if the contract events are synced up to a recent block.
	EventSyncer healthStatus `json:"event_syncer" swaggertype:"string" example:"good"`
	// Advanced contains the numbers behind the P2P status.
	Advanced struct {
		// Peers is the number of connected peers.
		Peers int `json:"peers"`
		// InboundConns is the number of connections opened by peers.
		InboundConns int `json:"inbound_conns"`
		// OutboundConns is the number of connections opened by the node.
		OutboundConns int `json:"outbound_conns"`
		// ListenAddresses lists the configured P2P addresses.
		ListenAddresses []string `json:"p2p_listen_addresses" example:"tcp://203.0.113.10:13001"`
	} `json:"advanced"`
}

func (hc HealthResponse) String() string {
	b, err := json.MarshalIndent(hc, "", "  ")
	if err != nil {
		return fmt.Sprintf("error marshaling HealthResponse: %s", err.Error())
	}
	return string(b)
}
