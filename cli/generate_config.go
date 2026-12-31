package cli

import (
	"encoding/hex"
	"fmt"
	"log"
	"math"
	"math/big"
	"os"
	"strings"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	p2pv1 "github.com/ssvlabs/ssv/network/p2p"
	"github.com/ssvlabs/ssv/networkconfig"
)

const (
	defaultOutputPath     = "./config/config.local.yaml"
	defaultLogLevel       = "info"
	defaultDBPath         = "./data/db"
	defaultDiscovery      = string(p2pv1.DiscoveryMDNS)
	sliceSeparator        = ","
	configFilePermissions = 0644
)

var (
	defaultNetwork = networkconfig.LocalTestnetSSV
)

var (
	outputPath              string
	logLevel                string
	dbPath                  string
	discovery               string
	consensusClient         string
	executionClient         string
	operatorPrivateKey      string
	metricsAPIPort          int
	ssvNetworkName          string
	ssvDomain               string
	ssvNextDomain           string
	ssvRegistrySyncOffset   uint64
	ssvRegistryContractAddr string
	ssvBootnodes            string
	ssvDiscoveryProtocolID  string
	ssvChainID              uint64
	ssvBooleForkEpoch       uint64
	ssvGlamsterdamForkEpoch uint64
)

type SSVConfig struct {
	Global struct {
		LogLevel string `yaml:"LogLevel,omitempty"`
	} `yaml:"global,omitempty"`
	DB struct {
		Path string `yaml:"Path,omitempty"`
	} `yaml:"db,omitempty"`
	ConsensusClient struct {
		Address string `yaml:"BeaconNodeAddr,omitempty"`
	} `yaml:"eth2,omitempty"`
	ExecutionClient struct {
		Address string `yaml:"ETH1Addr,omitempty"`
	} `yaml:"eth1,omitempty"`
	P2P struct {
		Discovery string `yaml:"Discovery,omitempty"`
	} `yaml:"p2p,omitempty"`
	SSV struct {
		CustomNetwork *networkconfig.SSV `yaml:"CustomNetwork,omitempty"`
	} `yaml:"ssv,omitempty"`
	OperatorPrivateKey string `yaml:"OperatorPrivateKey,omitempty"`
	MetricsAPIPort     int    `yaml:"MetricsAPIPort,omitempty"`
}

// generateConfigCmd is the command to generate ssv operator config.
var generateConfigCmd = &cobra.Command{
	Use:   "generate-config",
	Short: "generates ssv operator config",
	Run: func(cmd *cobra.Command, args []string) {
		if err := (&p2pv1.Config{Discovery: p2pv1.DiscoveryMode(discovery)}).ValidateDiscovery(); err != nil {
			log.Fatalf("Invalid discovery: %v", err)
		}

		network, err := networkFromFlags()
		if err != nil {
			log.Fatalf("Failed to build network config: %v", err)
		}

		var config SSVConfig
		config.Global.LogLevel = logLevel
		config.DB.Path = dbPath
		config.ConsensusClient.Address = consensusClient
		config.ExecutionClient.Address = executionClient
		config.P2P.Discovery = discovery
		config.OperatorPrivateKey = operatorPrivateKey
		config.MetricsAPIPort = metricsAPIPort
		config.SSV.CustomNetwork = network

		data, err := yaml.Marshal(&config)
		if err != nil {
			log.Fatalf("Failed to marshal YAML: %v", err)
		}

		err = os.WriteFile(outputPath, data, configFilePermissions)
		if err != nil {
			log.Fatalf("Failed to write file: %v", err)
		}

		log.Printf("Saved config into '%s':", outputPath)
		fmt.Println(string(data))
	},
}

// networkFromFlags builds the network config from the --ssv-* flags.
func networkFromFlags() (*networkconfig.SSV, error) {
	// Refused even with the Boole fork unscheduled: renaming the network later means a new database.
	if strings.Contains(ssvNetworkName, "/") {
		return nil, fmt.Errorf("invalid --ssv-network-name: %q contains a slash", ssvNetworkName)
	}
	domain, err := decodeHex(ssvDomain, 4)
	if err != nil {
		return nil, fmt.Errorf("invalid --ssv-domain: %w", err)
	}
	nextDomain, err := decodeHex(ssvNextDomain, 4)
	if err != nil {
		return nil, fmt.Errorf("invalid --ssv-next-domain: %w", err)
	}
	registryContractAddr, err := decodeHex(ssvRegistryContractAddr, ethcommon.AddressLength)
	if err != nil {
		return nil, fmt.Errorf("invalid --ssv-registry-contract-addr: %w", err)
	}
	discoveryProtocolID, err := decodeHex(ssvDiscoveryProtocolID, 6)
	if err != nil {
		return nil, fmt.Errorf("invalid --ssv-discovery-protocol-id: %w", err)
	}

	var bootnodes []string
	if ssvBootnodes != "" {
		bootnodes = strings.Split(ssvBootnodes, sliceSeparator)
	}

	forks := networkconfig.SSVForks{Boole: phase0.Epoch(ssvBooleForkEpoch)}
	// math.MaxUint64, the flag's default, means unscheduled, so the fork stays nil; 0 is a fork at genesis.
	if ssvGlamsterdamForkEpoch != math.MaxUint64 {
		forks.Glamsterdam = &networkconfig.GlamsterdamFork{Epoch: phase0.Epoch(ssvGlamsterdamForkEpoch)}
	}

	return &networkconfig.SSV{
		Name:                 ssvNetworkName,
		DomainType:           spectypes.DomainType(domain),
		NextDomainType:       spectypes.DomainType(nextDomain),
		RegistrySyncOffset:   new(big.Int).SetUint64(ssvRegistrySyncOffset),
		RegistryContractAddr: ethcommon.Address(registryContractAddr),
		Bootnodes:            bootnodes,
		DiscoveryProtocolID:  [6]byte(discoveryProtocolID),
		ChainID:              ssvChainID,
		Forks:                forks,
	}, nil
}

// decodeHex decodes a hex value of exactly size bytes, with or without the 0x prefix.
func decodeHex(value string, size int) ([]byte, error) {
	decoded, err := hex.DecodeString(strings.TrimPrefix(value, "0x"))
	if err != nil {
		return nil, err
	}
	if len(decoded) != size {
		return nil, fmt.Errorf("expected %d bytes, got %d", size, len(decoded))
	}
	return decoded, nil
}

func init() {
	generateConfigCmd.Flags().StringVarP(&outputPath, "output-path", "o", defaultOutputPath, "Output path for generated config")
	generateConfigCmd.Flags().StringVar(&logLevel, "log-level", defaultLogLevel, "Log level")
	generateConfigCmd.Flags().StringVar(&dbPath, "db-path", defaultDBPath, "DB path")
	generateConfigCmd.Flags().StringVar(&discovery, "discovery", defaultDiscovery, "Discovery mode (discv5, mdns, or none)")
	generateConfigCmd.Flags().StringVar(&consensusClient, "consensus-client", "", "Consensus client (required)")
	_ = generateConfigCmd.MarkFlagRequired("consensus-client")
	generateConfigCmd.Flags().StringVar(&executionClient, "execution-client", "", "Execution client (required)")
	_ = generateConfigCmd.MarkFlagRequired("execution-client")
	generateConfigCmd.Flags().StringVar(&operatorPrivateKey, "operator-private-key", "", "Secret key")
	generateConfigCmd.Flags().IntVar(&metricsAPIPort, "metrics-api-port", 0, "Metrics API port")

	generateConfigCmd.Flags().StringVar(&ssvNetworkName, "ssv-network-name", defaultNetwork.Name, "SSV network name")
	ssvDomainDefault := "0x" + hex.EncodeToString(defaultNetwork.DomainType[:])
	generateConfigCmd.Flags().StringVar(&ssvDomain, "ssv-domain", ssvDomainDefault, "SSV domain type")
	ssvNextDomainDefault := "0x" + hex.EncodeToString(defaultNetwork.NextDomainType[:])
	generateConfigCmd.Flags().StringVar(&ssvNextDomain, "ssv-next-domain", ssvNextDomainDefault, "SSV next domain type")
	generateConfigCmd.Flags().Uint64Var(&ssvRegistrySyncOffset, "ssv-registry-sync-offset", defaultNetwork.RegistrySyncOffset.Uint64(), "SSV registry sync offset")
	generateConfigCmd.Flags().StringVar(&ssvRegistryContractAddr, "ssv-registry-contract-addr", defaultNetwork.RegistryContractAddr.String(), "SSV registry contract addr")
	generateConfigCmd.Flags().StringVar(&ssvBootnodes, "ssv-bootnodes", strings.Join(defaultNetwork.Bootnodes, sliceSeparator), "SSV bootnodes (comma-separated)")
	ssvDiscoveryProtocolIDDefault := "0x" + hex.EncodeToString(defaultNetwork.DiscoveryProtocolID[:])
	generateConfigCmd.Flags().StringVar(&ssvDiscoveryProtocolID, "ssv-discovery-protocol-id", ssvDiscoveryProtocolIDDefault, "SSV discovery protocol ID")
	generateConfigCmd.Flags().Uint64Var(&ssvChainID, "ssv-chain-id", defaultNetwork.ChainID, "Execution-layer chain ID of the network")
	generateConfigCmd.Flags().Uint64Var(&ssvBooleForkEpoch, "ssv-boole-fork-epoch", math.MaxUint64, "Epoch at which the Boole fork occurs in the network (max uint64 means unscheduled)")
	generateConfigCmd.Flags().Uint64Var(&ssvGlamsterdamForkEpoch, "ssv-glamsterdam-fork-epoch", math.MaxUint64, "Epoch at which the SSV Glamsterdam fork occurs in the network, meant to be the chain's Gloas fork epoch (max uint64 means unscheduled)")

	RootCmd.AddCommand(generateConfigCmd)
}
