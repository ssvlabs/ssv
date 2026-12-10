// Package sharepoptest builds share proofs of possession and serializes sharesData, for tests and
// devnet tooling (scripts/sharepop-devnet). The node only parses and verifies: it never signs a proof
// and never serializes sharesData, so none of this is in package sharepop.
package sharepoptest

import (
	"bytes"

	"github.com/herumi/bls-eth-go-binary/bls"

	"github.com/ssvlabs/ssv/eth/sharepop"
)

// Sign returns π_i = Sign(sk_i, m_i). A real signer must derive PK, o_i and PK_i from the share it
// holds, never from a request.
func Sign(shareSecret *bls.SecretKey, r sharepop.Registration, operatorID uint64, encryptedKey []byte) []byte {
	sharePubKey := shareSecret.GetPublicKey().Serialize()
	m := sharepop.Message(r, sharePubKey, operatorID, encryptedKey)
	return shareSecret.SignByte(m[:]).Serialize()
}

// Bytes serializes sd in its layout.
func Bytes(sd *sharepop.SharesData) []byte {
	var b bytes.Buffer
	b.Write(sd.Signature)
	for _, pk := range sd.SharePublicKeys {
		b.Write(pk)
	}
	for _, enc := range sd.EncryptedKeys {
		b.Write(enc)
	}
	if sd.Layout == sharepop.LayoutPoP {
		for _, p := range sd.Proofs {
			b.Write(p)
		}
	}
	return b.Bytes()
}
