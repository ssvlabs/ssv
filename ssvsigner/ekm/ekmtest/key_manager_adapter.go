// Package ekmtest provides test helpers for code that signs through ekm.
package ekmtest

import (
	"context"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"

	"github.com/ssvlabs/ssv/ssvsigner/ekm"
)

// TestingKeyManagerAdapter adapts ssv-spec's TestingKeyManager to ekm.BeaconSigner.
type TestingKeyManagerAdapter struct {
	*spectestingutils.TestingKeyManager
}

var _ ekm.BeaconSigner = (*TestingKeyManagerAdapter)(nil)

func NewTestingKeyManagerAdapter(km *spectestingutils.TestingKeyManager) *TestingKeyManagerAdapter {
	return &TestingKeyManagerAdapter{
		TestingKeyManager: km,
	}
}

func (b TestingKeyManagerAdapter) SignBeaconObject(ctx context.Context, obj spectypes.HashRoot, domain phase0.Domain, pk phase0.BLSPubKey, slot phase0.Slot, domainType phase0.DomainType) (spectypes.Signature, phase0.Root, error) {
	return b.TestingKeyManager.SignBeaconObject(obj, domain, pk[:], domainType)
}

func (b TestingKeyManagerAdapter) IsAttestationSlashable(pk phase0.BLSPubKey, data *phase0.AttestationData) error {
	return b.TestingKeyManager.IsAttestationSlashable(pk[:], data)
}

func (b TestingKeyManagerAdapter) IsBeaconBlockSlashable(pk phase0.BLSPubKey, slot phase0.Slot) error {
	return b.TestingKeyManager.IsBeaconBlockSlashable(pk[:], slot)
}
