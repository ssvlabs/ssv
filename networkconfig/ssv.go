package networkconfig

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	spectypes "github.com/ssvlabs/ssv-spec/types"
)

var supportedSSVConfigs = map[string]*SSV{
	MainnetSSV.Name:      MainnetSSV,
	HoleskySSV.Name:      HoleskySSV,
	HoleskyStageSSV.Name: HoleskyStageSSV,
	LocalTestnetSSV.Name: LocalTestnetSSV,
	HoodiSSV.Name:        HoodiSSV,
	HoodiStageSSV.Name:   HoodiStageSSV,
	SepoliaSSV.Name:      SepoliaSSV,
}

func SSVConfigByName(name string) (*SSV, error) {
	if network, ok := supportedSSVConfigs[name]; ok {
		// A zero registry contract address means the config is a placeholder (e.g. a devnet whose
		// contract hasn't been deployed yet). Syncing from it would silently read an empty registry at
		// 0x0 and find no validators, so fail loudly rather than start against a misconfigured network.
		if network.RegistryContractAddr == (ethcommon.Address{}) {
			return nil, fmt.Errorf("network %q is not fully configured: zero registry contract address", name)
		}
		return network, nil
	}

	return nil, fmt.Errorf("network not supported: %v", name)
}

type SSV struct {
	// Name identifies the SSV network. Unlike Beacon.Name, it tells apart networks on the same beacon chain
	// (e.g. holesky and holesky-stage): a node refuses to start on a database created under another name.
	// From the Boole fork on it's also part of the gossip topics, so every node must use the same one and it
	// can't contain a slash.
	Name string
	// DomainType is the domain type currently active on the network. It's advertised in
	// the primary ENR entry and domain-separates SSV message signatures between networks.
	DomainType spectypes.DomainType
	// NextDomainType is the domain type expected to become active after the next fork.
	// Discovery accepts peers advertising either DomainType or a distinct non-zero
	// NextDomainType, so networks that need cross-client discovery around a fork must
	// set it. Zero means no next domain (discovery is strict to DomainType). YAML/JSON
	// parsing defaults it to DomainType when omitted; only configs built from struct
	// literals can leave it zero.
	NextDomainType       spectypes.DomainType
	RegistrySyncOffset   *big.Int
	RegistryContractAddr ethcommon.Address
	Bootnodes            []string
	DiscoveryProtocolID  [6]byte
	// TotalEthereumValidators value needs to be maintained — consider getting it from external API
	// with default or per-network value(s) as fallback
	TotalEthereumValidators int
	// ChainID is the execution-layer chain ID of the network. The share proof of possession signs it,
	// so it must be the same on every node; the node checks it against eth_chainId at startup.
	// Zero means unset, which is only allowed while the Glamsterdam fork is unscheduled.
	ChainID uint64
	Forks   SSVForks
	// GasLimitSchedule is the network's gas-limit schedule (EIP-8261 GAS_LIMIT_SCHEDULE), sorted by epoch: the
	// default target gas limit of proposer preferences (ScheduledGasLimit). It is the only source of that default,
	// never read from the beacon node, so every operator on the network signs the same value whichever beacon
	// client it runs. Copied from the upstream network config; a new entry has to ship in a release before its
	// epoch. nil when the network has none.
	GasLimitSchedule []GasLimitScheduleEntry
}

// SSVForks holds the resolved fork schedule; serialization goes through marshaledForks.
type SSVForks struct {
	Boole phase0.Epoch
	// Glamsterdam is the SSV protocol changes that activate at the same epoch as Ethereum's
	// Glamsterdam (Gloas) fork: the share proof of possession (placed by the event's block
	// timestamp) and the gossip message id v2 (placed by the wall-clock epoch). It is a separate
	// config value from the beacon Gloas fork epoch, which the node reads from the beacon node; nil
	// means unscheduled. A pointer so that the zero value of SSVForks stays unscheduled.
	Glamsterdam *GlamsterdamFork
}

// GlamsterdamFork is the single SSV-side activation epoch shared by the rules below. Each rule places
// its input on one side of Epoch in its own way:
//   - share proof of possession: a ValidatorAdded event is placed by the timestamp of the block its
//     log is in, never by the wall clock or the node version, so that every node, including one that
//     resyncs later, reaches the same verdict. In a block before the start of Epoch only the legacy
//     layout is valid (the PoP layout is malformed); at or after it only the PoP layout is valid, and
//     the proofs must verify (Network.SharePoPAtBlockTime).
//   - gossip message id v2: gossip has no block to key on, so the node's wall-clock epoch decides
//     (Network.GossipMsgIDV2).
type GlamsterdamFork struct {
	Epoch phase0.Epoch
}

func (s *SSV) String() string {
	marshaled, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}

	return string(marshaled)
}

type marshaledConfig struct {
	Name                    string            `json:"name,omitempty" yaml:"Name,omitempty"`
	DomainType              hexutil.Bytes     `json:"domain_type,omitempty" yaml:"DomainType,omitempty"`
	NextDomainType          hexutil.Bytes     `json:"next_domain_type,omitempty" yaml:"NextDomainType,omitempty"`
	RegistrySyncOffset      *big.Int          `json:"registry_sync_offset,omitempty" yaml:"RegistrySyncOffset,omitempty"`
	RegistryContractAddr    ethcommon.Address `json:"registry_contract_addr,omitempty" yaml:"RegistryContractAddr,omitempty"`
	Bootnodes               []string          `json:"bootnodes,omitempty" yaml:"Bootnodes,omitempty"`
	DiscoveryProtocolID     hexutil.Bytes     `json:"discovery_protocol_id,omitempty" yaml:"DiscoveryProtocolID,omitempty"`
	TotalEthereumValidators int               `json:"total_ethereum_validators,omitempty" yaml:"TotalEthereumValidators,omitempty"`
	ChainID                 uint64            `json:"chain_id,omitempty" yaml:"ChainID,omitempty"`
	// Forks is a pointer so unmarshaling can distinguish "forks block absent" (nil) from
	// "forks block present" (non-nil); marshaledForks then distinguishes per-fork fields.
	Forks            *marshaledForks         `json:"forks,omitempty" yaml:"Forks,omitempty"`
	GasLimitSchedule []GasLimitScheduleEntry `json:"gas_limit_schedule,omitempty" yaml:"GasLimitSchedule,omitempty"`
}

// marshaledForks is the wire form of SSVForks. Each fork epoch is a pointer so unmarshaling
// can distinguish "field omitted" (nil, defaults to never-activates) from an explicit epoch —
// otherwise an empty forks block (Forks: {}) would zero-value Boole to epoch 0 (fork-at-genesis).
type marshaledForks struct {
	Boole       *phase0.Epoch `json:"boole,omitempty" yaml:"Boole,omitempty"`
	Glamsterdam *phase0.Epoch `json:"glamsterdam,omitempty" yaml:"Glamsterdam,omitempty"`
}

// Helper method to avoid duplication between MarshalJSON and MarshalYAML
func (s *SSV) marshal() *marshaledConfig {
	// Mirror the unmarshal default: an unscheduled fork (the math.MaxUint64 sentinel) is
	// emitted as an absent field rather than spelling the magic number out in printed configs.
	forks := &marshaledForks{}
	if s.Forks.Boole != math.MaxUint64 {
		boole := s.Forks.Boole
		forks.Boole = &boole
	}
	if s.Forks.Glamsterdam != nil {
		epoch := s.Forks.Glamsterdam.Epoch
		forks.Glamsterdam = &epoch
	}
	return &marshaledConfig{
		Name:                    s.Name,
		DomainType:              s.DomainType[:],
		NextDomainType:          s.NextDomainType[:],
		RegistrySyncOffset:      s.RegistrySyncOffset,
		RegistryContractAddr:    s.RegistryContractAddr,
		Bootnodes:               s.Bootnodes,
		DiscoveryProtocolID:     s.DiscoveryProtocolID[:],
		TotalEthereumValidators: s.TotalEthereumValidators,
		ChainID:                 s.ChainID,
		Forks:                   forks,
		GasLimitSchedule:        s.GasLimitSchedule,
	}
}

func (s *SSV) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.marshal())
}

func (s *SSV) MarshalYAML() (any, error) {
	return s.marshal(), nil
}

// Helper method to avoid duplication between UnmarshalJSON and UnmarshalYAML
func (s *SSV) unmarshalFromConfig(aux marshaledConfig) error {
	if len(aux.DomainType) != 4 {
		return fmt.Errorf("invalid domain type length: expected 4 bytes, got %d", len(aux.DomainType))
	}
	if len(aux.NextDomainType) != 0 && len(aux.NextDomainType) != 4 {
		return fmt.Errorf("invalid next domain type length: expected 4 bytes, got %d", len(aux.NextDomainType))
	}

	if len(aux.NextDomainType) == 0 {
		aux.NextDomainType = aux.DomainType
	}

	if len(aux.DiscoveryProtocolID) != 6 {
		return fmt.Errorf("invalid discovery protocol ID length: expected 6 bytes, got %d", len(aux.DiscoveryProtocolID))
	}

	// If the config has no "forks" block at all (e.g. a stale custom-network YAML/JSON
	// predating the Boole fork), an empty block ("Forks: {}"), or a block that omits Boole,
	// default Boole to "never activates" rather than letting it zero-value to epoch 0
	// (fork-at-genesis). Only an explicit "forks: {Boole: <epoch>}" is honored verbatim.
	// This protects custom-network operators from silently jumping to post-fork behavior
	// when they haven't opted in.
	forks := SSVForks{Boole: math.MaxUint64}
	if aux.Forks != nil {
		if aux.Forks.Boole != nil {
			forks.Boole = *aux.Forks.Boole
		}
		if aux.Forks.Glamsterdam != nil {
			forks.Glamsterdam = &GlamsterdamFork{Epoch: *aux.Forks.Glamsterdam}
		}
	}

	gasLimitSchedule, err := NewGasLimitSchedule(aux.GasLimitSchedule)
	if err != nil {
		return fmt.Errorf("invalid gas limit schedule: %w", err)
	}

	*s = SSV{
		Name:                    aux.Name,
		DomainType:              spectypes.DomainType(aux.DomainType),
		NextDomainType:          spectypes.DomainType(aux.NextDomainType),
		RegistrySyncOffset:      aux.RegistrySyncOffset,
		RegistryContractAddr:    aux.RegistryContractAddr,
		Bootnodes:               aux.Bootnodes,
		DiscoveryProtocolID:     [6]byte(aux.DiscoveryProtocolID),
		TotalEthereumValidators: aux.TotalEthereumValidators,
		ChainID:                 aux.ChainID,
		Forks:                   forks,
		GasLimitSchedule:        gasLimitSchedule,
	}

	return nil
}

func (s *SSV) UnmarshalYAML(unmarshal func(any) error) error {
	var aux marshaledConfig
	if err := unmarshal(&aux); err != nil {
		return err
	}

	return s.unmarshalFromConfig(aux)
}

func (s *SSV) UnmarshalJSON(data []byte) error {
	var aux marshaledConfig
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}

	return s.unmarshalFromConfig(aux)
}
