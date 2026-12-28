# SSV-Signer E2E Tests

End-to-end testing suite for SSV-Signer slashing protection functionality.

## Overview

This E2E suite tests all three slashing protection databases:

1. **LocalKeyManager's BadgerDB** - Used when SSV Node signs directly
2. **RemoteKeyManager's BadgerDB** - Used when SSV-Signer handles signing
3. **Web3Signer's PostgreSQL** - Final protection layer for remote signing

The tests validate that each database correctly prevents slashable operations in both signing paths:
- **Local path**: SSV Node with LocalKeyManager → Direct signing
- **Remote path**: SSV Node → SSV-Signer with RemoteKeyManager → Web3Signer

## Test Environment

- **Web3Signer 26.12.0** with PostgreSQL slashing protection database; `TestGloasForkInfo` also runs 25.11.0, with `--network=hoodi` on both images
- **Gloas fork** scheduled at `testenv.GloasForkEpoch` in both the test beacon config and Web3Signer (`--Xnetwork-gloas-fork-epoch`), since mainnet hasn't scheduled it; only suites that move the clock past it run on Gloas
- **TLS Security**: Mandatory HTTPS with self-signed certificates
- **Docker containers** managed via testcontainers-go

## Security Model

The E2E tests use **mandatory TLS** for all connections:
- **Web3Signer**: HTTPS with PKCS12 keystore
- **SSV-Signer**: TLS client with certificate fingerprint verification
- **Certificates**: Auto-generated for each test run

> **Note**: Database migrations in `testdata/migrations/` are copied from Web3Signer. When upgrading Web3Signer versions, check for new migrations at: https://github.com/Consensys/web3signer/tree/26.12.0/slashing-protection/src/main/resources/migrations/postgresql

## Test Structure

```
e2e/
├── suite.go                    # Shared E2ETestSuite
├── common/                     # Utilities (keys, beacon objects, mocks)
├── signing/                    # Test implementations
│   ├── attestation_test.go     # Attestation slashing tests
│   ├── proposer_test.go        # Block proposal slashing tests
│   ├── gloas_test.go           # Gloas (ePBS) signing consistency tests
│   ├── gloas_fork_info_test.go # Gloas signing through deployed Web3Signer setups
│   ├── share_removal_test.go   # Removal of shares, repeated and of leftover ones
│   └── ...                     # More tests to be implemented
├── testenv/                    # Container & environment management
└── testdata/migrations/        # Web3Signer DB migrations
```

## Available Tests

### Attestation Slashing (`TestAttestationSlashing`)
- Double vote protection
- Surrounding/surrounded vote protection
- Valid progression testing
- Concurrent signing safety
- Container restart persistence

### Block Proposal Slashing (`TestBlockSlashing`)  
- Double proposal protection
- Lower slot proposal protection
- Valid progression testing
- Concurrent signing safety
- Container restart persistence

### Gloas Signing (`TestGloasSigning`)
- Local and remote signers agree at a Gloas slot on the block, aggregate, payload attestation, proposer preferences and builder request auth, and on the older requests the node still sends there: attestation (with a payload-status index), randao reveal, aggregation slot, sync committee message, selection proof and contribution
- They also agree on a pre-Gloas aggregate, which stays on the legacy request type
- Web3Signer refuses a signing root that doesn't match the request's data, which is what makes those matches meaningful
- The remote signer refuses the self-built execution-payload envelope

### Gloas Through Deployed Setups (`TestGloasForkInfo`)
- Runs once per deployed Web3Signer setup, both with `--network=hoodi` and the node's config at Hoodi's Gloas epoch 143616: 25.11.0, whose own Hoodi schedule has no Gloas, and 26.12.0, whose schedule has it
- Local and remote signers agree at Gloas slots on the block, attestations with index 0 and 1, randao reveal, aggregation slot and the sync committee requests, with Fulu-slot controls; on 26.12.0 also aggregates at the last Fulu and first Gloas slots and at a later Gloas slot (Web3Signer picks their container from its own schedule) and a payload attestation (accepted only with Gloas in that schedule); on 25.11.0 the Gloas aggregates and the payload attestation must be refused
- Both sides of the fork epoch: randao and sync committee message at the last Fulu and first Gloas slots, the aggregation slot and an attestation at the first Gloas slot

### Share Removal (`TestShareRemoval`)
- Removing a share twice is no error, whether it has signed (Web3Signer answers `not_active`) or not (`not_found`)
- Only leftover shares are removed: those that the key manager added and that aren't registered
- A removed share can be added again, with slashing protection intact

## Running Tests

### Requirements

- Docker (for testcontainers)
- Go 1.26+
- ~2GB available memory for containers

### Quick Start

The easiest way to run tests is using the provided Makefile:

```bash
# From ssvsigner directory
make test-e2e     # Builds Docker image and runs all tests
```

### Manual Testing

If you prefer to run tests manually:

```bash
# Build Docker image (from repository root)
docker build -f ssvsigner/Dockerfile -t ssv-signer:latest .

# Run tests (from ssvsigner/e2e directory)
go test ./signing/                                   # All tests
go test ./signing/ -run TestAttestationSlashing      # Attestation tests only
go test ./signing/ -run TestBlockSlashing            # Proposer tests only
go test ./signing/ -run TestGloasSigning             # Gloas tests only
```

## Key Features

- **Triple Protection**: Tests LocalKeyManager, RemoteKeyManager, and Web3Signer slashing protection
- **Container Isolation**: Fresh environment per test with persistent volumes to test slashing protection database persistence across restarts
- **Comprehensive Coverage**: Slashing protection, concurrency, and restart scenarios
- **Easy Extension**: Shared test suite enables adding new signing domains

