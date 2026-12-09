// Package sharepop implements the share proof of possession (PoP) of a ValidatorAdded event:
// every share key in the registration signs a message naming that registration, so a node accepts
// a registration only if the holder of every share secret agreed to it.
//
// A registration in the PoP layout is verified in five steps: 1. sharesData has the length of a
// layout (Parse); 2. every key and signature is a canonical point, not the identity, in the
// prime-order subgroup (CheckEncodings); 3. the registration signature verifies; 4. the share keys
// interpolate to the validator key; 5. every proof verifies (VerifyProofs). Steps 3 and 4 are the
// event handler's, the same as for the legacy layout.
//
// The package is pure: it parses, builds and verifies, and keeps no state. The fork rule (which
// layout an event may use) lives in networkconfig.Network.SharePoPAtBlockTime.
package sharepop

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/herumi/bls-eth-go-binary/bls"
)

func init() {
	// Idempotent; the node initializes herumi the same way (ssv-spec types). Repeated here so the
	// package is usable on its own, e.g. by tooling.
	if err := bls.Init(bls.BLS12_381); err != nil {
		panic(err)
	}
	if err := bls.SetETHmode(bls.EthModeDraft07); err != nil {
		panic(err)
	}
}

const (
	// Tag is the domain tag of the PoP message, 16 ASCII bytes with no NUL.
	Tag = "SSV_SHARE_POP_V1"

	SignatureLength    = 96
	PublicKeyLength    = 48
	EncryptedKeyLength = 256
	// PreimageLength is the length of the PoP message preimage.
	PreimageLength = len(Tag) + 8 + 20 + 20 + 2 + PublicKeyLength + PublicKeyLength + 8 + 32
)

// Layout is the layout of an event's sharesData.
type Layout int

const (
	// LayoutLegacy is σ ‖ PK_1..PK_n ‖ Enc_1..Enc_n.
	LayoutLegacy Layout = iota
	// LayoutPoP is σ ‖ PK_1..PK_n ‖ Enc_1..Enc_n ‖ π_1..π_n.
	LayoutPoP
)

// LegacyLength is the sharesData length of the legacy layout for n operators.
func LegacyLength(n int) int { return SignatureLength + (PublicKeyLength+EncryptedKeyLength)*n }

// PoPLength is the sharesData length of the PoP layout for n operators.
func PoPLength(n int) int { return LegacyLength(n) + SignatureLength*n }

// ErrIncorrectLength is returned by Parse when sharesData fits neither layout.
var ErrIncorrectLength = errors.New("shares length is not correct")

// SharesData is a parsed sharesData. Slices alias the input.
type SharesData struct {
	Layout          Layout
	Signature       []byte
	SharePublicKeys [][]byte
	EncryptedKeys   [][]byte
	// Proofs is nil for LayoutLegacy.
	Proofs [][]byte
}

// Parse splits sharesData for operatorCount operators. The layout follows from the length alone;
// whether that layout is allowed for the event is the caller's decision. Every width is fixed: the
// ciphertext width is never derived from the remaining length.
func Parse(shares []byte, operatorCount int) (*SharesData, error) {
	if operatorCount <= 0 {
		return nil, fmt.Errorf("%w: no operators", ErrIncorrectLength)
	}
	var layout Layout
	switch len(shares) {
	case LegacyLength(operatorCount):
		layout = LayoutLegacy
	case PoPLength(operatorCount):
		layout = LayoutPoP
	default:
		return nil, fmt.Errorf("%w: got %d, want %d (legacy) or %d (pop)",
			ErrIncorrectLength, len(shares), LegacyLength(operatorCount), PoPLength(operatorCount))
	}

	pubKeysOffset := SignatureLength
	encOffset := pubKeysOffset + PublicKeyLength*operatorCount
	proofsOffset := encOffset + EncryptedKeyLength*operatorCount

	sd := &SharesData{
		Layout:          layout,
		Signature:       shares[:SignatureLength:SignatureLength],
		SharePublicKeys: split(shares[pubKeysOffset:encOffset], PublicKeyLength),
		EncryptedKeys:   split(shares[encOffset:proofsOffset], EncryptedKeyLength),
	}
	if layout == LayoutPoP {
		sd.Proofs = split(shares[proofsOffset:], SignatureLength)
	}
	return sd, nil
}

func split(buf []byte, width int) [][]byte {
	out := make([][]byte, 0, len(buf)/width)
	for len(buf) >= width {
		out = append(out, buf[:width:width])
		buf = buf[width:]
	}
	return out
}

// Registration names the registration that every proof in it signs.
type Registration struct {
	ChainID         uint64
	Contract        ethcommon.Address // the SSVNetwork proxy, i.e. the log's address
	Owner           ethcommon.Address // msg.sender of the registration
	Nonce           uint16            // the owner's registration nonce, mod 2^16
	ValidatorPubKey []byte            // PK, 48 bytes
}

// Preimage returns the preimage of m_i for share i: tag ‖ chainId ‖ contract ‖ owner ‖ nonce ‖ PK ‖
// PK_i ‖ o_i ‖ keccak256(Enc_i), integers big-endian, no length prefixes.
func Preimage(r Registration, sharePubKey []byte, operatorID uint64, encryptedKey []byte) []byte {
	b := make([]byte, 0, PreimageLength)
	b = append(b, Tag...)
	b = binary.BigEndian.AppendUint64(b, r.ChainID)
	b = append(b, r.Contract.Bytes()...)
	b = append(b, r.Owner.Bytes()...)
	b = binary.BigEndian.AppendUint16(b, r.Nonce)
	b = append(b, r.ValidatorPubKey...)
	b = append(b, sharePubKey...)
	b = binary.BigEndian.AppendUint64(b, operatorID)
	b = append(b, crypto.Keccak256(encryptedKey)...)
	return b
}

// Message returns m_i = keccak256(Preimage(...)), the 32-byte digest the share key signs.
func Message(r Registration, sharePubKey []byte, operatorID uint64, encryptedKey []byte) [32]byte {
	return [32]byte(crypto.Keccak256(Preimage(r, sharePubKey, operatorID, encryptedKey)))
}

// ErrEncoding is wrapped by CheckEncodings errors.
var ErrEncoding = errors.New("invalid encoding")

// ErrProof is wrapped by VerifyProofs errors.
var ErrProof = errors.New("invalid share proof of possession")

// CheckEncodings checks step 2 of the verification: PK and every PK_i are canonical compressed G1
// points, not the identity, in the prime-order subgroup; σ and every π_i are canonical compressed G2
// points, not the identity, in the subgroup. Only for the PoP layout: the legacy layout keeps
// today's checks unchanged so that no pre-fork verdict changes.
func CheckEncodings(validatorPubKey []byte, sd *SharesData) error {
	if err := checkPublicKey(validatorPubKey); err != nil {
		return fmt.Errorf("%w: validator public key: %w", ErrEncoding, err)
	}
	for i, pk := range sd.SharePublicKeys {
		if err := checkPublicKey(pk); err != nil {
			return fmt.Errorf("%w: share public key %d: %w", ErrEncoding, i, err)
		}
	}
	if err := checkSignature(sd.Signature); err != nil {
		return fmt.Errorf("%w: registration signature: %w", ErrEncoding, err)
	}
	for i, p := range sd.Proofs {
		if err := checkSignature(p); err != nil {
			return fmt.Errorf("%w: proof %d: %w", ErrEncoding, i, err)
		}
	}
	return nil
}

func checkPublicKey(b []byte) error {
	if len(b) != PublicKeyLength {
		return fmt.Errorf("length %d", len(b))
	}
	var pk bls.PublicKey
	if err := pk.Deserialize(bytes.Clone(b)); err != nil {
		return err
	}
	if pk.IsZero() {
		return errors.New("identity point")
	}
	if !pk.IsValidOrder() {
		return errors.New("not in the prime-order subgroup")
	}
	if !bytes.Equal(pk.Serialize(), b) {
		return errors.New("non-canonical encoding")
	}
	return nil
}

func checkSignature(b []byte) error {
	if len(b) != SignatureLength {
		return fmt.Errorf("length %d", len(b))
	}
	var sig bls.Sign
	if err := sig.Deserialize(bytes.Clone(b)); err != nil {
		return err
	}
	if sig.IsZero() {
		return errors.New("identity point")
	}
	if !sig.IsValidOrder() {
		return errors.New("not in the prime-order subgroup")
	}
	if !bytes.Equal(sig.Serialize(), b) {
		return errors.New("non-canonical encoding")
	}
	return nil
}

// VerifyProofs checks step 5: Verify(PK_i, m_i, π_i) for every i, one by one. The error names the
// first share whose proof fails. Callers run CheckEncodings first.
func VerifyProofs(r Registration, operatorIDs []uint64, sd *SharesData) error {
	if sd.Layout != LayoutPoP {
		return fmt.Errorf("%w: not the PoP layout", ErrProof)
	}
	if len(operatorIDs) != len(sd.SharePublicKeys) || len(sd.Proofs) != len(sd.SharePublicKeys) || len(sd.EncryptedKeys) != len(sd.SharePublicKeys) {
		return fmt.Errorf("%w: %d operators, %d keys, %d ciphertexts, %d proofs", ErrProof,
			len(operatorIDs), len(sd.SharePublicKeys), len(sd.EncryptedKeys), len(sd.Proofs))
	}
	for i, operatorID := range operatorIDs {
		var pk bls.PublicKey
		if err := pk.Deserialize(bytes.Clone(sd.SharePublicKeys[i])); err != nil {
			return fmt.Errorf("%w: share %d (operator %d): public key: %w", ErrProof, i, operatorID, err)
		}
		var sig bls.Sign
		if err := sig.Deserialize(bytes.Clone(sd.Proofs[i])); err != nil {
			return fmt.Errorf("%w: share %d (operator %d): proof: %w", ErrProof, i, operatorID, err)
		}
		m := Message(r, sd.SharePublicKeys[i], operatorID, sd.EncryptedKeys[i])
		if !sig.VerifyByte(&pk, m[:]) {
			return fmt.Errorf("%w: share %d (operator %d)", ErrProof, i, operatorID)
		}
	}
	return nil
}
