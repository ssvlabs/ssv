package runner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/herumi/bls-eth-go-binary/bls"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/ssvsigner"
)

func signBeaconObject(
	ctx context.Context,
	runner Runner,
	networkConfig *networkconfig.Network,
	duty *spectypes.ValidatorDuty,
	obj spectypes.HashRoot,
	slot phase0.Slot,
	signatureDomain phase0.DomainType,
) (*spectypes.PartialSignatureMessage, error) {
	if networkConfig == nil {
		return nil, fmt.Errorf("network config is nil")
	}
	epoch := networkConfig.EstimatedEpochAtSlot(slot)
	domain, err := runner.GetBeaconNode().DomainData(ctx, epoch, signatureDomain)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch beacon domain: %w", err)
	}
	return signAsValidator(ctx, runner, duty.ValidatorIndex, obj, slot, signatureDomain, domain)
}

func signAsValidator(
	ctx context.Context,
	runner Runner,
	validatorIndex phase0.ValidatorIndex,
	obj spectypes.HashRoot,
	slot phase0.Slot,
	signatureDomain phase0.DomainType,
	domain phase0.Domain,
) (*spectypes.PartialSignatureMessage, error) {
	share, ok := runner.GetShares()[validatorIndex]
	if !ok {
		return nil, fmt.Errorf("unknown validator index %d", validatorIndex)
	}
	sig, r, err := runner.GetSigner().SignBeaconObject(
		ctx,
		obj,
		domain,
		phase0.BLSPubKey(share.SharePubKey),
		slot,
		signatureDomain,
	)
	if err != nil {
		return nil, fmt.Errorf("could not sign beacon object: %w", err)
	}

	return &spectypes.PartialSignatureMessage{
		PartialSignature: sig,
		SigningRoot:      r,
		Signer:           runner.GetOperatorSigner().GetOperatorID(),
		ValidatorIndex:   validatorIndex,
	}, nil
}

// Validate message content without verifying signatures and slot.
func (b *BaseRunner) validatePartialSigMsg(
	psigMsgs *spectypes.PartialSignatureMessages,
	expectedSlot phase0.Slot,
) error {
	if err := psigMsgs.Validate(); err != nil {
		return fmt.Errorf("PartialSignatureMessages invalid: %w", err)
	}

	if psigMsgs.Slot < expectedSlot {
		// This message is targeting a slot that's already passed - our runner cannot process it anymore
		return spectypes.WrapError(spectypes.PartialSigMessageInvalidSlotErrorCode, fmt.Errorf(
			"invalid partial sig slot: %d, expected slot: %d",
			psigMsgs.Slot,
			expectedSlot,
		))
	}
	if psigMsgs.Slot > expectedSlot {
		return NewRetryableError(withCode(spectypes.PartialSigMessageFutureSlotErrorCode, fmt.Errorf(
			"%w: message slot: %d, expected slot: %d",
			ErrFuturePartialSigMsg,
			psigMsgs.Slot,
			expectedSlot,
		)))
	}

	msgSigner := ssvtypes.PartialSigMsgSigner(psigMsgs)

	// Get committee (unique for runner)
	var shareSample *spectypes.Share
	for _, share := range b.Share {
		shareSample = share
		break
	}
	if shareSample == nil {
		return errors.New("can not get committee because there is not a single Share in runner")
	}
	committee := shareSample.Committee

	// Check if signer is in committee
	signerInCommittee := false
	for _, operator := range committee {
		if operator.Signer == msgSigner {
			signerInCommittee = true
			break
		}
	}
	if !signerInCommittee {
		return errors.New("unknown signer")
	}

	return nil
}

// Validate if runner has a share for each ValidatorIndex in the PartialSignatureMessages.Messages
func (b *BaseRunner) validateValidatorIndexInPartialSigMsg(
	psigMsgs *spectypes.PartialSignatureMessages,
) error {
	for _, msg := range psigMsgs.Messages {
		// Check if it has the validator index share
		_, ok := b.Share[msg.ValidatorIndex]
		if !ok {
			return spectypes.NewError(spectypes.UnknownValidatorIndexErrorCode, "unknown validator index")
		}
	}
	return nil
}

func (b *BaseRunner) verifyBeaconPartialSignature(signer spectypes.OperatorID, signature spectypes.Signature, root [32]byte,
	committee []*spectypes.ShareMember) error {
	for _, n := range committee {
		if n.Signer == signer {
			pk, err := ssvtypes.DeserializeBLSPublicKey(n.SharePubKey)
			if err != nil {
				return fmt.Errorf("could not deserialized pk: %w", err)
			}
			sig := &bls.Sign{}
			if err := sig.Deserialize(signature); err != nil {
				return fmt.Errorf("could not deserialized Signature: %w", err)
			}

			// verify
			if !sig.VerifyByte(&pk, root[:]) {
				return errors.New("wrong signature")
			}
			return nil
		}
	}
	return errors.New("unknown signer")
}

// Stores the container's existing signature or the new one, depending on their validity. If both are invalid, remove the existing one
func (b *BaseRunner) resolveDuplicateSignature(container *ssv.PartialSigContainer, msg *spectypes.PartialSignatureMessage) {
	// For committee duties, message validation does not assert that a partial-signature
	// validator index belongs to a validator this operator holds a share for (see
	// knowledge-base#2), so a message can carry an index absent from b.Share. Without the
	// validator's committee we cannot verify either signature, so drop any stored entry for
	// it rather than dereferencing a nil share.
	share, ok := b.Share[msg.ValidatorIndex]
	if !ok {
		container.Remove(msg.ValidatorIndex, msg.Signer, msg.SigningRoot)
		return
	}

	// Check previous signature validity
	previousSignature, err := container.GetSignature(msg.ValidatorIndex, msg.Signer, msg.SigningRoot)
	if err == nil {
		err = b.verifyBeaconPartialSignature(
			msg.Signer,
			previousSignature,
			msg.SigningRoot,
			share.Committee,
		)
		if err == nil {
			// Keep the previous signature since it's correct
			return
		}
	}

	// Previous signature is incorrect or doesn't exist
	container.Remove(msg.ValidatorIndex, msg.Signer, msg.SigningRoot)

	// Hold the new signature, if correct
	err = b.verifyBeaconPartialSignature(
		msg.Signer,
		msg.PartialSignature,
		msg.SigningRoot,
		share.Committee,
	)
	if err == nil {
		container.AddSignature(msg)
	}
}

// slowSigningFailure is how long a failed signing request can take before isSignerTimeout counts it as a timeout.
const slowSigningFailure = 2 * time.Second

// isSignerTimeout reports whether a signing request that failed with err after took means the signer didn't answer
// in time (e.g. a remote signer that's down or overloaded) rather than refusing the object. Any failure but a refusal
// (ssvsigner.IsRefusal) that took slowSigningFailure counts too: a server behind the signer may have timed out, as
// when Web3Signer hangs and ssv-signer answers 500.
func isSignerTimeout(err error, took time.Duration) bool {
	var netErr net.Error
	return (took >= slowSigningFailure && !ssvsigner.IsRefusal(err)) ||
		errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout())
}
