# SSV Config Generator

**SSV Config Generator** is a command-line tool designed to generate configuration file for SSV Node. It streamlines the setup process by allowing users to specify various parameters through flags, which are then compiled into a YAML configuration file. This tool ensures that the SSV network setup is consistent, customizable, and easy to manage.

## Table of Contents

- [Usage](#usage)
  - [Flags](#flags)
- [Examples](#examples)
- [Configuration](#configuration)

## Usage

The `generate-config` command allows you to generate a YAML configuration file by specifying various parameters through command-line flags.

### Syntax

```bash
  ssvnode generate-config [flags]
```

### Flags

| Flag                                 | Type   | Default                           | Description                                                                |
|--------------------------------------|--------|-----------------------------------|----------------------------------------------------------------------------|
| `--output-path`                      | string | `./config/config.local.yaml`      | Output path for the generated configuration file.                          |
| `--log-level`                        | string | `info`                            | Sets the logging level (e.g., `debug`, `info`, `warn`, `error`).           |
| `--db-path`                          | string | `./data/db`                       | Path to the database directory.                                            |
| `--discovery`                        | string | `mdns`                            | Discovery method (`discv5`, `mdns`, or `none`).                            |
| `--consensus-client`                 | string | _Mandatory_                       | Address of the consensus client (e.g., `http://localhost:9000`).           |
| `--execution-client`                 | string | _Mandatory_                       | Address of the execution client (e.g., `http://localhost:8545`).           |
| `--operator-private-key`             | string |                                   | Secret key for the operator.                                               |
| `--metrics-api-port`                 | int    | `0`                               | Port number for the Metrics API (set to `0` to disable).                   |
| `--ssv-network-name`                 | string | Derived from local testnet config | Name of the network.                                                       |
| `--ssv-domain`                       | string | Derived from local testnet config | Hex-encoded domain type (prefixed with `0x`).                              |
| `--ssv-next-domain`                  | string | Derived from local testnet config | Hex-encoded domain type used from the Boole fork on (prefixed with `0x`).  |
| `--ssv-registry-sync-offset`         | uint64 | Derived from local testnet config | Registry sync offset for the network.                                      |
| `--ssv-registry-contract-addr`       | string | Derived from local testnet config | Ethereum address of the network registry contract (e.g., `0xYourAddress`). |
| `--ssv-bootnodes`                    | string | Derived from local testnet config | Comma-separated list of network bootnodes.                                 |
| `--ssv-discovery-protocol-id`        | string | Derived from local testnet config | Hex-encoded discovery protocol ID (prefixed with `0x`).                    |
| `--ssv-chain-id`                     | uint64 | Derived from local testnet config | Execution-layer chain ID of the network.                                   |
| `--ssv-boole-fork-epoch`             | uint64 | Unscheduled (max uint64)          | Epoch at which the Boole fork occurs in the network.                       |
| `--ssv-glamsterdam-fork-epoch`       | uint64 | Unscheduled (max uint64)          | Epoch at which the SSV Glamsterdam fork occurs in the network.             |


**Note:** The `--consensus-client` and `--execution-client` flags are mandatory and must be provided when running the CLI.

**Note:** The SSV Glamsterdam fork is meant to activate at the chain's Gloas fork epoch, but the node doesn't pick that epoch up from the beacon node. On a chain with Gloas scheduled, set `--ssv-glamsterdam-fork-epoch` to the Gloas fork epoch and `--ssv-chain-id` to the execution-layer chain ID, with the same values on every node. With the fork scheduled, the node refuses to start if its execution client reports a different chain ID.

**Note:** A custom network should have its own `--ssv-network-name`, the same on every node. The name is part of the gossip topics from the Boole fork on, so it can't contain a slash, and it keeps a node from starting on another network's database.

## Examples

### Basic Configuration

Generate a configuration file with default settings, specifying only the mandatory flags:

```bash
ssvnode generate-config \
  --consensus-client "http://localhost:9000" \
  --execution-client "http://localhost:8545"
```

This command generates a `config.local.yaml` file in the `./config` directory with default settings for all other parameters.

### Custom Output Path and Log Level

Generate a configuration file with a custom output path and set the log level to `debug`:

```bash
ssvnode generate-config \
  --consensus-client "http://consensus.example.com:9000" \
  --execution-client "http://execution.example.com:8545" \
  --output-path "/etc/ssv/config.yaml" \
  --log-level "debug"
```

### Specify Operator Private Key and Enable Metrics API

Generate a configuration with an operator's private key and enable the Metrics API on port `8080`:

```bash
ssvnode generate-config \
  --consensus-client "http://consensus.example.com:9000" \
  --execution-client "http://execution.example.com:8545" \
  --operator-private-key "your-operator-private-key" \
  --metrics-api-port 8080
```

### Advanced Network Configuration

Customize network settings such as bootnodes, discovery protocol ID, fork epoch, etc:

```bash
ssvnode generate-config \
  --consensus-client "http://consensus.example.com:9000" \
  --execution-client "http://execution.example.com:8545" \
  --ssv-network-name "my-network" \
  --ssv-domain "0x12345678" \
  --ssv-next-domain "0x12345679" \
  --ssv-registry-sync-offset 50 \
  --ssv-registry-contract-addr "0x1234567890abcdef1234567890abcdef12345678" \
  --ssv-bootnodes "enode://bootnode1@127.0.0.1:30303,enode://bootnode2@127.0.0.1:30304" \
  --ssv-discovery-protocol-id "0x1234567890ab" \
  --ssv-chain-id 12345 \
  --ssv-glamsterdam-fork-epoch 10
```

## Configuration

The generated YAML configuration file (`config.local.yaml` by default) follows the structure defined by the `SSVConfig` struct. Below is an overview of each section and its corresponding fields:

### YAML Structure

```yaml
global:
  LogLevel: info
db:
  Path: ./data/db
eth2:
  BeaconNodeAddr: http://localhost:9000
eth1:
  ETH1Addr: http://localhost:8545
p2p:
  Discovery: mdns
ssv:
  CustomNetwork:
    Name: my-network
    DomainType: "0x12345678"
    NextDomainType: "0x12345679"
    RegistrySyncOffset: "50"
    RegistryContractAddr: "0x1234567890abcdef1234567890abcdef12345678"
    Bootnodes:
      - "enode://bootnode1@127.0.0.1:30303"
      - "enode://bootnode2@127.0.0.1:30304"
    DiscoveryProtocolID: "0x1234567890ab"
    ChainID: 12345
    Forks:
      Glamsterdam: 10
OperatorPrivateKey: your-operator-private-key
MetricsAPIPort: 8080
```

### Sections

- **global**
    - `LogLevel`: Specifies the logging level (e.g., `debug`, `info`, `warn`, `error`).

- **db**
    - `Path`: Path to the database directory.

- **eth2**
    - `BeaconNodeAddr`: Address of the consensus client (Beacon Node).

- **eth1**
    - `ETH1Addr`: Address of the execution client (ETH1 Node).

- **p2p**
    - `Discovery`: Peer-to-peer discovery method: `discv5` (default), `mdns`, or `none`. A `none` node runs no discovery: it has only its `TrustedPeers` and the peers that dial it. Trusted peers are dialed once, at startup, so one that disconnects stays disconnected unless it dials back. Any other value stops the node at startup.

- **ssv**
    - `CustomNetwork`: Contains custom network parameters.
        - `Name`: Name of the network.
        - `DomainType`: Hex-encoded domain type (prefixed with `0x`).
        - `NextDomainType`: Hex-encoded domain type used from the Boole fork on (prefixed with `0x`).
        - `RegistrySyncOffset`: Registry sync offset for the network.
        - `RegistryContractAddr`: Ethereum address of the network registry contract.
        - `Bootnodes`: List of network bootnodes.
        - `DiscoveryProtocolID`: Hex-encoded discovery protocol ID (prefixed with `0x`).
        - `ChainID`: Execution-layer chain ID of the network.
        - `Forks`: Epochs of the SSV forks. An unscheduled fork is left out.
            - `Boole`: Epoch at which the Boole fork occurs in the network.
            - `Glamsterdam`: Epoch at which the SSV Glamsterdam fork occurs in the network.

- **OperatorPrivateKey**
    - `OperatorPrivateKey`: Secret key for the operator.

- **MetricsAPIPort**
    - `MetricsAPIPort`: Port number for the Metrics API.