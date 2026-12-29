package sharepop_test

import (
	"bytes"
	"crypto/sha3"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/herumi/bls-eth-go-binary/bls"
	"github.com/stretchr/testify/require"

	"github.com/ssvlabs/ssv/eth/sharepop"
	"github.com/ssvlabs/ssv/eth/sharepop/sharepoptest"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
)

var testOperatorIDs = []uint64{11, 22, 33, 44}

// testSplit splits a fresh validator key into shares at the operator IDs (degree len-2... quorum-1).
func testSplit(t *testing.T, operatorIDs []uint64) (*bls.SecretKey, []*bls.SecretKey) {
	t.Helper()
	quorum := len(operatorIDs) - (len(operatorIDs)-1)/3
	msk := make([]bls.SecretKey, quorum)
	for i := range msk {
		msk[i].SetByCSPRNG()
	}
	shares := make([]*bls.SecretKey, len(operatorIDs))
	for i, id := range operatorIDs {
		var blsID bls.ID
		require.NoError(t, blsID.SetDecString(fmt.Sprint(id)))
		shares[i] = &bls.SecretKey{}
		require.NoError(t, shares[i].Set(msk, &blsID))
	}
	return &msk[0], shares
}

type testRegistration struct {
	reg    sharepop.Registration
	sk     *bls.SecretKey
	shares []*bls.SecretKey
	sd     *sharepop.SharesData
}

func newTestRegistration(t *testing.T) *testRegistration {
	t.Helper()
	sk, shares := testSplit(t, testOperatorIDs)
	reg := sharepop.Registration{
		ChainID:         3151908,
		Contract:        ethcommon.HexToAddress("0xBFfF570853d97636b78ebf262af953308924D3D8"),
		Owner:           ethcommon.HexToAddress("0xe25583099ba105d9ec0a67f5ae86d90e50036425"),
		Nonce:           7,
		ValidatorPubKey: sk.GetPublicKey().Serialize(),
	}
	m0 := crypto.Keccak256([]byte(fmt.Sprintf("%s:%d", reg.Owner.String(), reg.Nonce)))
	sd := &sharepop.SharesData{Layout: sharepop.LayoutPoP, Signature: sk.SignByte(m0).Serialize()}
	for i, share := range shares {
		enc := bytes.Repeat([]byte{byte(i + 1)}, sharepop.EncryptedKeyLength)
		sd.SharePublicKeys = append(sd.SharePublicKeys, share.GetPublicKey().Serialize())
		sd.EncryptedKeys = append(sd.EncryptedKeys, enc)
		sd.Proofs = append(sd.Proofs, sharepoptest.Sign(share, reg, testOperatorIDs[i], enc))
	}
	return &testRegistration{reg: reg, sk: sk, shares: shares, sd: sd}
}

func TestPreimageLayout(t *testing.T) {
	require.Equal(t, 202, sharepop.PreimageLength)

	reg := sharepop.Registration{
		ChainID:         0x0102030405060708,
		Contract:        ethcommon.BytesToAddress(bytes.Repeat([]byte{0xc0}, 20)),
		Owner:           ethcommon.BytesToAddress(bytes.Repeat([]byte{0x0e}, 20)),
		Nonce:           0xabcd,
		ValidatorPubKey: bytes.Repeat([]byte{0xaa}, sharepop.PublicKeyLength),
	}
	sharePK := bytes.Repeat([]byte{0xbb}, sharepop.PublicKeyLength)
	enc := bytes.Repeat([]byte{0xee}, sharepop.EncryptedKeyLength)
	got := sharepop.Preimage(reg, sharePK, 0x1122334455667788, enc)

	var want []byte
	want = append(want, "SSV_SHARE_POP_V1"...)
	want = binary.BigEndian.AppendUint64(want, 0x0102030405060708)
	want = append(want, bytes.Repeat([]byte{0xc0}, 20)...)
	want = append(want, bytes.Repeat([]byte{0x0e}, 20)...)
	want = append(want, 0xab, 0xcd)
	want = append(want, bytes.Repeat([]byte{0xaa}, 48)...)
	want = append(want, bytes.Repeat([]byte{0xbb}, 48)...)
	want = binary.BigEndian.AppendUint64(want, 0x1122334455667788)
	want = append(want, crypto.Keccak256(enc)...)
	require.Equal(t, want, got)
	require.Len(t, got, sharepop.PreimageLength)
	require.Equal(t, [32]byte(crypto.Keccak256(want)), sharepop.Message(reg, sharePK, 0x1122334455667788, enc))
}

func TestParse(t *testing.T) {
	for _, n := range []int{4, 7, 10, 13} {
		legacy := make([]byte, sharepop.LegacyLength(n))
		pop := make([]byte, sharepop.PoPLength(n))
		require.Equal(t, 96+304*n, len(legacy))
		require.Equal(t, 96+400*n, len(pop))

		for i := range pop {
			pop[i] = byte(i)
		}
		sd, err := sharepop.Parse(pop, n)
		require.NoError(t, err)
		require.Equal(t, sharepop.LayoutPoP, sd.Layout)
		require.Len(t, sd.SharePublicKeys, n)
		require.Len(t, sd.EncryptedKeys, n)
		require.Len(t, sd.Proofs, n)
		for _, enc := range sd.EncryptedKeys {
			require.Len(t, enc, sharepop.EncryptedKeyLength, "the ciphertext width is fixed, not derived from the remaining length")
		}
		require.Equal(t, pop[96+304*n:96+304*n+96], sd.Proofs[0])
		require.Equal(t, pop, sharepoptest.Bytes(sd))
		requireFullSliceCaps(t, sd)

		sd, err = sharepop.Parse(legacy, n)
		require.NoError(t, err)
		require.Equal(t, sharepop.LayoutLegacy, sd.Layout)
		require.Nil(t, sd.Proofs)
		require.Equal(t, legacy, sharepoptest.Bytes(sd))
		requireFullSliceCaps(t, sd)

		for _, bad := range []int{0, sharepop.LegacyLength(n) - 1, sharepop.LegacyLength(n) + 1, sharepop.PoPLength(n) + 96, sharepop.PoPLength(n) - 1} {
			_, err := sharepop.Parse(make([]byte, bad), n)
			require.ErrorIs(t, err, sharepop.ErrIncorrectLength, "length %d", bad)
		}
	}
	_, err := sharepop.Parse(nil, 0)
	require.ErrorIs(t, err, sharepop.ErrIncorrectLength)
}

// requireFullSliceCaps asserts that every field of sd has cap == len, so an append to one field
// reallocates instead of overwriting the next field of the shared input buffer.
func requireFullSliceCaps(t *testing.T, sd *sharepop.SharesData) {
	t.Helper()
	require.Equal(t, len(sd.Signature), cap(sd.Signature), "signature")
	for _, field := range [][][]byte{sd.SharePublicKeys, sd.EncryptedKeys, sd.Proofs} {
		for i, b := range field {
			require.Equal(t, len(b), cap(b), "item %d", i)
		}
	}
	before := bytes.Clone(sd.SharePublicKeys[0])
	grown := append(sd.Signature, 0xff)
	require.Len(t, grown, sharepop.SignatureLength+1)
	require.Equal(t, before, sd.SharePublicKeys[0], "an append to the signature spilled into PK_1")
}

func TestVerifyProofs(t *testing.T) {
	r := newTestRegistration(t)
	require.NoError(t, sharepop.CheckEncodings(r.reg.ValidatorPubKey, r.sd))
	require.NoError(t, sharepop.VerifyProofs(r.reg, testOperatorIDs, r.sd))

	t.Run("operator ids", func(t *testing.T) {
		ids := []uint64{11, 22, 33, 45}
		require.ErrorIs(t, sharepop.VerifyProofs(r.reg, ids, r.sd), sharepop.ErrProof)
		require.ErrorIs(t, sharepop.VerifyProofs(r.reg, testOperatorIDs[:3], r.sd), sharepop.ErrProof)
	})
	t.Run("legacy layout", func(t *testing.T) {
		legacy := *r.sd
		legacy.Layout, legacy.Proofs = sharepop.LayoutLegacy, nil
		require.ErrorIs(t, sharepop.VerifyProofs(r.reg, testOperatorIDs, &legacy), sharepop.ErrProof)
	})
}

// TestShiftedSharesAreRejected shifts every share by a·o_i. The shifted keys still interpolate to PK,
// and π_i + Sign(a·o_i, m_i) is a valid signature on the old m_i under the shifted key. Because m_i
// names PK_i, the node computes a different message for the shifted key and the proof fails.
func TestShiftedSharesAreRejected(t *testing.T) {
	r := newTestRegistration(t)

	var a bls.SecretKey
	a.SetByCSPRNG()

	shifted := &sharepop.SharesData{Layout: sharepop.LayoutPoP, Signature: r.sd.Signature, EncryptedKeys: r.sd.EncryptedKeys}
	for i, id := range testOperatorIDs {
		// d_i = a·o_i: the polynomial 0 + a·x evaluated at o_i.
		var blsID bls.ID
		require.NoError(t, blsID.SetDecString(fmt.Sprint(id)))
		var zero, d bls.SecretKey
		require.NoError(t, d.Set([]bls.SecretKey{zero, a}, &blsID))

		pk := r.shares[i].GetPublicKey()
		pk.Add(d.GetPublicKey())
		shifted.SharePublicKeys = append(shifted.SharePublicKeys, pk.Serialize())

		// π_i + d_i·H(m_i), with m_i over the ORIGINAL share key: valid only if m_i didn't name PK_i.
		m := sharepop.Message(r.reg, r.sd.SharePublicKeys[i], id, r.sd.EncryptedKeys[i])
		var proof bls.Sign
		require.NoError(t, proof.Deserialize(r.sd.Proofs[i]))
		proof.Add(d.SignByte(m[:]))
		require.True(t, proof.VerifyByte(pk, m[:]), "the shifted proof is valid on the old message")
		shifted.Proofs = append(shifted.Proofs, proof.Serialize())
	}

	require.NoError(t, ssvtypes.ValidateSharePublicKeys(r.reg.ValidatorPubKey, testOperatorIDs, shifted.SharePublicKeys),
		"the shifted keys still reconstruct PK, so the share key check passes")
	require.NoError(t, sharepop.CheckEncodings(r.reg.ValidatorPubKey, shifted))
	require.ErrorIs(t, sharepop.VerifyProofs(r.reg, testOperatorIDs, shifted), sharepop.ErrProof)
}

// katFile is testdata/vectors.json, written by testdata/gen_vectors.py: an independent
// implementation (py_ecc for BLS, pycryptodome for Keccak-256, the preimage built field by field from
// its layout) so that a mistake made symmetrically in Preimage/Sign/VerifyProofs can't pass.
type katFile struct {
	Ciphersuite string      `json:"ciphersuite"`
	Vectors     []katVector `json:"vectors"`
	Wrong       struct {
		Base                      string `json:"base"`
		BasicCiphersuiteSignature string `json:"basic_ciphersuite_signature"`
		SHA3Digest                string `json:"sha3_digest"`
		SHA3DigestSignature       string `json:"sha3_digest_signature"`
		UnhashedPreimageSignature string `json:"unhashed_preimage_signature"`
	} `json:"wrong_ciphersuite"`
	Encodings map[string]struct {
		Canonical string `json:"canonical"`
		Encoding  string `json:"encoding"`
	} `json:"encodings"`
}

type katVector struct {
	Name                        string `json:"name"`
	ChainID                     uint64 `json:"chain_id"`
	Contract                    string `json:"contract"`
	Owner                       string `json:"owner"`
	EarlierValidatorAddedEvents uint64 `json:"earlier_validator_added_events"`
	Nonce                       uint64 `json:"nonce"`
	ValidatorSecretKey          string `json:"validator_secret_key"`
	ValidatorPublicKey          string `json:"validator_public_key"`
	ShareSecretKey              string `json:"share_secret_key"`
	SharePublicKey              string `json:"share_public_key"`
	OperatorID                  uint64 `json:"operator_id"`
	EncryptedKey                string `json:"encrypted_key"`
	Preimage                    string `json:"preimage"`
	Digest                      string `json:"digest"`
	Signature                   string `json:"signature"`
}

func loadKAT(t *testing.T) *katFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "vectors.json"))
	require.NoError(t, err)
	var f katFile
	require.NoError(t, json.Unmarshal(raw, &f))
	require.Equal(t, "BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_", f.Ciphersuite)
	require.NotEmpty(t, f.Vectors)
	return &f
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

func katSecret(t *testing.T, s string) *bls.SecretKey {
	t.Helper()
	var sk bls.SecretKey
	require.NoError(t, sk.Deserialize(unhex(t, s)))
	return &sk
}

func (v katVector) registration(t *testing.T) sharepop.Registration {
	return sharepop.Registration{
		ChainID:         v.ChainID,
		Contract:        ethcommon.HexToAddress(v.Contract),
		Owner:           ethcommon.HexToAddress(v.Owner),
		Nonce:           uint16(v.Nonce),
		ValidatorPubKey: unhex(t, v.ValidatorPublicKey),
	}
}

// katSharesData puts the vector's share at index 2 of a 4-share PoP registration and returns it with
// the operator IDs. The other three shares are independent fixed keys signed by the Go code: neither
// CheckEncodings nor VerifyProofs checks that the PK_i lie on one polynomial (that is step 4, done
// elsewhere), so independent keys are enough here.
func katSharesData(t *testing.T, v katVector) (*sharepop.SharesData, []uint64) {
	t.Helper()
	const at = 2
	reg := v.registration(t)
	ids := []uint64{v.OperatorID + 1, v.OperatorID + 2, v.OperatorID, v.OperatorID + 3}
	validatorSK := katSecret(t, v.ValidatorSecretKey)
	sd := &sharepop.SharesData{Layout: sharepop.LayoutPoP, Signature: validatorSK.SignByte([]byte("m_0 is not under test")).Serialize()}
	for i, id := range ids {
		if i == at {
			sd.SharePublicKeys = append(sd.SharePublicKeys, unhex(t, v.SharePublicKey))
			sd.EncryptedKeys = append(sd.EncryptedKeys, unhex(t, v.EncryptedKey))
			sd.Proofs = append(sd.Proofs, unhex(t, v.Signature))
			continue
		}
		var sk bls.SecretKey
		require.NoError(t, sk.SetHexString(fmt.Sprintf("%x", 0x5eed+i)))
		enc := bytes.Repeat([]byte{byte(i)}, sharepop.EncryptedKeyLength)
		sd.SharePublicKeys = append(sd.SharePublicKeys, sk.GetPublicKey().Serialize())
		sd.EncryptedKeys = append(sd.EncryptedKeys, enc)
		sd.Proofs = append(sd.Proofs, sharepoptest.Sign(&sk, reg, id, enc))
	}
	return sd, ids
}

func TestKnownAnswerVectors(t *testing.T) {
	f := loadKAT(t)
	names := map[string]bool{}
	for _, v := range f.Vectors {
		names[v.Name] = true
		t.Run(v.Name, func(t *testing.T) {
			// The nonce is the count of the owner's earlier ValidatorAdded logs mod 2^16.
			require.Equal(t, v.EarlierValidatorAddedEvents%(1<<16), v.Nonce)
			require.Equal(t, uint16(v.EarlierValidatorAddedEvents), uint16(v.Nonce))

			// herumi and py_ecc agree on the secret-key encoding and the derived public keys.
			shareSK := katSecret(t, v.ShareSecretKey)
			require.Equal(t, v.SharePublicKey, hex.EncodeToString(shareSK.GetPublicKey().Serialize()))
			require.Equal(t, v.ValidatorPublicKey, hex.EncodeToString(katSecret(t, v.ValidatorSecretKey).GetPublicKey().Serialize()))

			reg := v.registration(t)
			sharePK, enc := unhex(t, v.SharePublicKey), unhex(t, v.EncryptedKey)
			require.Equal(t, v.Preimage, hex.EncodeToString(sharepop.Preimage(reg, sharePK, v.OperatorID, enc)))
			m := sharepop.Message(reg, sharePK, v.OperatorID, enc)
			require.Equal(t, v.Digest, hex.EncodeToString(m[:]))
			// BLS signing is deterministic, so the signature must match byte for byte.
			require.Equal(t, v.Signature, hex.EncodeToString(sharepoptest.Sign(shareSK, reg, v.OperatorID, enc)))

			sd, ids := katSharesData(t, v)
			require.NoError(t, sharepop.CheckEncodings(reg.ValidatorPubKey, sd))
			require.NoError(t, sharepop.VerifyProofs(reg, ids, sd))

			// The same through the wire format.
			parsed, err := sharepop.Parse(sharepoptest.Bytes(sd), len(ids))
			require.NoError(t, err)
			require.Equal(t, sharepop.LayoutPoP, parsed.Layout)
			require.NoError(t, sharepop.CheckEncodings(reg.ValidatorPubKey, parsed))
			require.NoError(t, sharepop.VerifyProofs(reg, ids, parsed))

			// A proof is bound to its operator slot and to every registration field.
			swapped := append([]uint64(nil), ids...)
			swapped[2], swapped[3] = swapped[3], swapped[2]
			require.ErrorIs(t, sharepop.VerifyProofs(reg, swapped, sd), sharepop.ErrProof)
			other := reg
			other.Nonce++
			require.ErrorIs(t, sharepop.VerifyProofs(other, ids, sd), sharepop.ErrProof)
			other = reg
			other.ChainID++
			require.ErrorIs(t, sharepop.VerifyProofs(other, ids, sd), sharepop.ErrProof)
		})
	}
	for _, want := range []string{"basic", "nonce_max", "nonce_wrapped", "mainnet", "hoodi", "large_operator_id"} {
		require.True(t, names[want], "vector %q missing", want)
	}

	// Signatures by the right key over the right preimage, but with the wrong ciphersuite or hash.
	// Each is a valid G2 point, so CheckEncodings passes it; only VerifyProofs can reject it.
	t.Run("wrong ciphersuite", func(t *testing.T) {
		var base katVector
		for _, v := range f.Vectors {
			if v.Name == f.Wrong.Base {
				base = v
			}
		}
		require.Equal(t, f.Wrong.Base, base.Name)
		pre := unhex(t, base.Preimage)
		sha3Digest := sha3.Sum256(pre)
		require.Equal(t, f.Wrong.SHA3Digest, hex.EncodeToString(sha3Digest[:]))
		require.NotEqual(t, base.Digest, f.Wrong.SHA3Digest, "SHA3-256 and Keccak-256 differ")

		for name, sig := range map[string]string{
			"NUL ciphersuite (G2Basic) over m_i":      f.Wrong.BasicCiphersuiteSignature,
			"POP ciphersuite over SHA3-256(preimage)": f.Wrong.SHA3DigestSignature,
			"POP ciphersuite over the raw preimage":   f.Wrong.UnhashedPreimageSignature,
		} {
			t.Run(name, func(t *testing.T) {
				reg := base.registration(t)
				sd, ids := katSharesData(t, base)
				sd.Proofs[2] = unhex(t, sig)
				require.NotEqual(t, base.Signature, sig)
				require.NoError(t, sharepop.CheckEncodings(reg.ValidatorPubKey, sd))
				err := sharepop.VerifyProofs(reg, ids, sd)
				require.ErrorIs(t, err, sharepop.ErrProof)
				require.Contains(t, err.Error(), "share 2 ")
			})
		}
	})
}

// g1Stage and g2Stage replay checkPublicKey/checkSignature one step at a time against herumi and
// name the first step that rejects b, so the test log shows which check is load-bearing.
func g1Stage(b []byte) string {
	var pk bls.PublicKey
	if err := pk.Deserialize(bytes.Clone(b)); err != nil {
		return "herumi Deserialize: " + err.Error()
	}
	switch {
	case pk.IsZero():
		return "IsZero"
	case !pk.IsValidOrder():
		return "IsValidOrder"
	case !bytes.Equal(pk.Serialize(), b):
		return "re-serialize comparison"
	}
	return "accepted"
}

func g2Stage(b []byte) string {
	var sig bls.Sign
	if err := sig.Deserialize(bytes.Clone(b)); err != nil {
		return "herumi Deserialize: " + err.Error()
	}
	switch {
	case sig.IsZero():
		return "IsZero"
	case !sig.IsValidOrder():
		return "IsValidOrder"
	case !bytes.Equal(sig.Serialize(), b):
		return "re-serialize comparison"
	}
	return "accepted"
}

// slot puts a bad encoding into one place of a registration and returns the validator key to check.
type slot struct {
	name  string
	group int // 1 for G1 (keys), 2 for G2 (signatures)
	put   func(r *testRegistration, b []byte) []byte
}

var slots = []slot{
	{"validator key", 1, func(r *testRegistration, b []byte) []byte { return b }},
	{"share key", 1, func(r *testRegistration, b []byte) []byte {
		r.sd.SharePublicKeys[1] = b
		return r.reg.ValidatorPubKey
	}},
	{"registration signature", 2, func(r *testRegistration, b []byte) []byte {
		r.sd.Signature = b
		return r.reg.ValidatorPubKey
	}},
	{"proof", 2, func(r *testRegistration, b []byte) []byte {
		r.sd.Proofs[3] = b
		return r.reg.ValidatorPubKey
	}},
}

func TestCheckEncodings(t *testing.T) {
	f := loadKAT(t)
	identityG1 := append([]byte{0xc0}, make([]byte, sharepop.PublicKeyLength-1)...)
	identityG2 := append([]byte{0xc0}, make([]byte, sharepop.SignatureLength-1)...)

	type badEncoding struct {
		name string
		b    []byte
		// stage is the first check that rejects b with herumi's default settings (order
		// verification on at Deserialize), as a prefix of g1Stage/g2Stage. Pinned so that a herumi
		// upgrade that moves a rejection shows up here; CheckEncodings must reject either way.
		stage string
	}
	enc := func(name string) []byte {
		e, ok := f.Encodings[name]
		require.True(t, ok, name)
		return unhex(t, e.Encoding)
	}
	// herumi Deserialize accepts the infinity flag with a non-zero x as the identity (it ignores
	// the trailing bytes); it is caught as the identity, and the re-serialize comparison would
	// catch it too.
	g1 := []badEncoding{
		{"identity", identityG1, "IsZero"},
		{"non-subgroup point on E(Fp)", enc("non_subgroup_g1"), "herumi Deserialize"},
		{"x + p (x >= field modulus)", enc("g1_x_plus_p"), "herumi Deserialize"},
		{"infinity flag with non-zero x", enc("g1_infinity_nonzero_x"), "IsZero"},
		{"infinity flag with sign bit", enc("g1_infinity_sign_bit"), "herumi Deserialize"},
		{"compression flag cleared", enc("g1_uncompressed_flag_cleared"), "herumi Deserialize"},
		{"last bit of x flipped, off the curve", enc("g1_last_bit_flip_off_curve"), "herumi Deserialize"},
		{"last bit of x flipped, on the curve outside G1", enc("g1_last_bit_flip_on_curve_non_subgroup"), "herumi Deserialize"},
		{"short", identityG1[:47], "length"},
	}
	g2 := []badEncoding{
		{"identity", identityG2, "IsZero"},
		{"non-subgroup point on E'(Fp2)", enc("non_subgroup_g2"), "herumi Deserialize"},
		{"x_im + p (x_im >= field modulus)", enc("g2_x_im_plus_p"), "herumi Deserialize"},
		{"x_re + p (x_re >= field modulus)", enc("g2_x_re_plus_p"), "herumi Deserialize"},
		{"infinity flag with non-zero x", enc("g2_infinity_nonzero_x"), "IsZero"},
		{"infinity flag with sign bit", enc("g2_infinity_sign_bit"), "herumi Deserialize"},
		{"short", identityG2[:95], "length"},
	}

	for _, s := range slots {
		cases := g1
		stage := g1Stage
		if s.group == 2 {
			cases, stage = g2, g2Stage
		}
		for _, tc := range cases {
			t.Run(s.name+"/"+tc.name, func(t *testing.T) {
				got := "length"
				if len(tc.b) == sharepop.PublicKeyLength*s.group {
					got = stage(tc.b)
				}
				t.Logf("rejected by: %s", got)
				require.NotEqual(t, "accepted", got)
				require.True(t, strings.HasPrefix(got, tc.stage), "want %q, got %q", tc.stage, got)
				r := newTestRegistration(t)
				pk := s.put(r, tc.b)
				require.ErrorIs(t, sharepop.CheckEncodings(pk, r.sd), sharepop.ErrEncoding)
			})
		}
	}

	t.Run("uncompressed flag cleared on a proof", func(t *testing.T) {
		r := newTestRegistration(t)
		p := bytes.Clone(r.sd.Proofs[1])
		p[0] &^= 0x80
		r.sd.Proofs[1] = p
		require.ErrorIs(t, sharepop.CheckEncodings(r.reg.ValidatorPubKey, r.sd), sharepop.ErrEncoding)
	})

	// The x + p cases are non-canonical encodings of valid points: canonical is accepted.
	t.Run("canonical forms of the x + p cases are accepted", func(t *testing.T) {
		require.Equal(t, "accepted", g1Stage(unhex(t, f.Encodings["g1_x_plus_p"].Canonical)))
		require.Equal(t, "accepted", g2Stage(unhex(t, f.Encodings["g2_x_im_plus_p"].Canonical)))
		require.Equal(t, "accepted", g2Stage(unhex(t, f.Encodings["g2_x_re_plus_p"].Canonical)))
	})
}

// TestSignBitFlipped: flipping the sign bit of a compressed key encodes -P, a different valid key.
// That is canonical, so CheckEncodings accepts it; the proof then fails as a wrong key.
func TestSignBitFlipped(t *testing.T) {
	f := loadKAT(t)
	e := f.Encodings["g1_sign_bit_flipped"]
	canonical, flipped := unhex(t, e.Canonical), unhex(t, e.Encoding)
	require.Equal(t, "accepted", g1Stage(flipped))
	var p, q bls.PublicKey
	require.NoError(t, p.Deserialize(canonical))
	require.NoError(t, q.Deserialize(flipped))
	p.Add(&q)
	require.True(t, p.IsZero(), "the flipped encoding is the negated key")

	r := newTestRegistration(t)
	neg := bytes.Clone(r.sd.SharePublicKeys[1])
	neg[0] ^= 0x20
	r.sd.SharePublicKeys[1] = neg
	require.NoError(t, sharepop.CheckEncodings(r.reg.ValidatorPubKey, r.sd))
	err := sharepop.VerifyProofs(r.reg, testOperatorIDs, r.sd)
	require.ErrorIs(t, err, sharepop.ErrProof)
	require.Contains(t, err.Error(), "share 1 ")
}

// TestSubgroupCheckWithoutDeserializeOrder: herumi verifies the subgroup order inside Deserialize
// by default, so with default settings the explicit IsValidOrder in checkPublicKey/checkSignature
// never fires. It is the only subgroup check left if anything in the process turns herumi's order
// verification off; this test does that and asserts the non-subgroup points are still rejected.
func TestSubgroupCheckWithoutDeserializeOrder(t *testing.T) {
	f := loadKAT(t)
	g1 := unhex(t, f.Encodings["non_subgroup_g1"].Encoding)
	g2 := unhex(t, f.Encodings["non_subgroup_g2"].Encoding)
	r := newTestRegistration(t)

	bls.VerifyPublicKeyOrder(false)
	bls.VerifySignatureOrder(false)
	t.Cleanup(func() {
		// herumi's default; nothing in the node changes it.
		bls.VerifyPublicKeyOrder(true)
		bls.VerifySignatureOrder(true)
	})

	require.Equal(t, "IsValidOrder", g1Stage(g1))
	require.Equal(t, "IsValidOrder", g2Stage(g2))
	require.ErrorIs(t, sharepop.CheckEncodings(g1, r.sd), sharepop.ErrEncoding)
	sd := *r.sd
	sd.Proofs = append([][]byte(nil), r.sd.Proofs...)
	sd.Proofs[0] = g2
	require.ErrorIs(t, sharepop.CheckEncodings(r.reg.ValidatorPubKey, &sd), sharepop.ErrEncoding)
	require.NoError(t, sharepop.CheckEncodings(r.reg.ValidatorPubKey, r.sd), "valid registrations still pass")
}
