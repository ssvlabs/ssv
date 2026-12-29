// Command sharepop-devnet (a devnet-only test tool, not shipped with the node) rewrites a devnet keyshares file into registration payloads for the share
// proof of possession fork tests. It is a devnet tool, not operator tooling: it decrypts every share
// with the operators' RSA keys (which a devnet has), recovers the validator key, and re-signs.
//
// For each selected keyshare it writes sharesData for a given owner nonce, in one of the modes:
//
//	legacy          σ ‖ PK_i ‖ Enc_i (today's layout)
//	pop             σ ‖ PK_i ‖ Enc_i ‖ π_i (valid proofs)
//	pop-bad-nonce   valid σ, proofs signed for nonce+1
//	pop-swapped     valid σ, proofs of the first two shares swapped
//	pop-bad-chain   valid σ, proofs signed for another chain ID
//
// The nonce counts every earlier ValidatorAdded of the owner, accepted or not, so a script that mixes
// modes passes the running nonce of each registration.
package main

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/herumi/bls-eth-go-binary/bls"

	"github.com/ssvlabs/ssv/eth/sharepop"
	"github.com/ssvlabs/ssv/eth/sharepop/sharepoptest"
	"github.com/ssvlabs/ssv/ssvsigner/keys"
)

type keysharesFile struct {
	Shares []keyshare `json:"shares"`
}

type keyshare struct {
	Data    map[string]any `json:"data"`
	Payload struct {
		PublicKey   string   `json:"publicKey"`
		OperatorIDs []uint64 `json:"operatorIds"`
		SharesData  string   `json:"sharesData"`
	} `json:"payload"`
}

func main() {
	var (
		in       = flag.String("in", "", "input keyshares JSON (legacy layout)")
		out      = flag.String("out", "", "output keyshares JSON")
		keysDir  = flag.String("keys-dir", "", "directory of operator-*/{public_key.txt,unencrypted_private_key.txt}")
		chainID  = flag.Uint64("chain-id", 3151908, "chain ID")
		contract = flag.String("contract", "0xBFfF570853d97636b78ebf262af953308924D3D8", "SSVNetwork proxy address")
		owner    = flag.String("owner", "", "owner address (msg.sender of the registration)")
		nonce    = flag.Uint("nonce", 0, "owner nonce of the first selected keyshare; +1 per keyshare")
		from     = flag.Int("from", 0, "index of the first keyshare to take")
		count    = flag.Int("count", 1, "number of keyshares to take")
		mode     = flag.String("mode", "pop", "legacy | pop | pop-bad-nonce | pop-swapped | pop-bad-chain")
	)
	flag.Parse()
	if *in == "" || *out == "" || *keysDir == "" || *owner == "" {
		flag.Usage()
		os.Exit(2)
	}

	var file keysharesFile
	raw, err := os.ReadFile(*in)
	must(err)
	must(json.Unmarshal(raw, &file))
	if *from < 0 || *count < 1 || *from+*count > len(file.Shares) {
		log.Fatalf("keyshares [%d, %d) out of range (%d keyshares)", *from, *from+*count, len(file.Shares))
	}

	opKeys := loadOperatorKeys(*keysDir)
	ownerAddr := ethcommon.HexToAddress(*owner)

	var result keysharesFile
	for k, ks := range file.Shares[*from : *from+*count] {
		n := uint16(*nonce) + uint16(k) // #nosec G115 -- devnet tool, nonce mod 2^16 as the node keeps it
		ks.Payload.SharesData = "0x" + hex.EncodeToString(rewrite(ks, opKeys, ownerAddr, n, *chainID, ethcommon.HexToAddress(*contract), *mode))
		ks.Data["ownerNonce"] = n
		ks.Data["ownerAddress"] = ownerAddr.Hex()
		ks.Data["sharePoPMode"] = *mode
		result.Shares = append(result.Shares, ks)
		log.Printf("keyshare %d: validator %s nonce %d mode %s", *from+k, ks.Payload.PublicKey, n, *mode)
	}

	b, err := json.MarshalIndent(result, "", "  ")
	must(err)
	must(os.WriteFile(*out, b, 0o600))
}

func rewrite(ks keyshare, opKeys map[string]keys.OperatorPrivateKey, owner ethcommon.Address, nonce uint16, chainID uint64, contract ethcommon.Address, mode string) []byte {
	ids := ks.Payload.OperatorIDs
	shares, err := hex.DecodeString(strings.TrimPrefix(ks.Payload.SharesData, "0x"))
	must(err)
	sd, err := sharepop.Parse(shares, len(ids))
	must(err)
	if sd.Layout != sharepop.LayoutLegacy {
		log.Fatalf("input keyshare %s is not in the legacy layout", ks.Payload.PublicKey)
	}
	validatorPK, err := hex.DecodeString(strings.TrimPrefix(ks.Payload.PublicKey, "0x"))
	must(err)

	operators, _ := ks.Data["operators"].([]any)
	if len(operators) != len(ids) {
		log.Fatalf("keyshare %s: %d operators in data, %d ids", ks.Payload.PublicKey, len(operators), len(ids))
	}

	// Decrypt every share and check it against its public key.
	shareSKs := make([]bls.SecretKey, len(ids))
	blsIDs := make([]bls.ID, len(ids))
	for i, id := range ids {
		op, _ := operators[i].(map[string]any)
		opKey, ok := opKeys[fmt.Sprint(op["operatorKey"])]
		if !ok || uint64(op["id"].(float64)) != id {
			log.Fatalf("keyshare %s: no RSA key for operator %d", ks.Payload.PublicKey, id)
		}
		plain, err := opKey.Decrypt(sd.EncryptedKeys[i])
		must(err)
		must(shareSKs[i].SetHexString(strings.TrimPrefix(string(plain), "0x")))
		if string(shareSKs[i].GetPublicKey().Serialize()) != string(sd.SharePublicKeys[i]) {
			log.Fatalf("keyshare %s: operator %d share does not match its public key", ks.Payload.PublicKey, id)
		}
		must(blsIDs[i].SetDecString(fmt.Sprint(id)))
	}

	// Recover the validator key from all shares (any quorum would do).
	var sk bls.SecretKey
	must(sk.Recover(shareSKs, blsIDs))
	if string(sk.GetPublicKey().Serialize()) != string(validatorPK) {
		log.Fatalf("keyshare %s: recovered key does not match the validator public key", ks.Payload.PublicKey)
	}

	// σ over m0 = keccak256("<owner checksummed>:<nonce>"), as the node checks it.
	m0 := crypto.Keccak256([]byte(fmt.Sprintf("%s:%d", owner.String(), nonce)))
	sd.Signature = sk.SignByte(m0).Serialize()

	if mode == "legacy" {
		return sharepoptest.Bytes(sd)
	}

	reg := sharepop.Registration{ChainID: chainID, Contract: contract, Owner: owner, Nonce: nonce, ValidatorPubKey: validatorPK}
	switch mode {
	case "pop", "pop-swapped":
	case "pop-bad-nonce":
		reg.Nonce++
	case "pop-bad-chain":
		reg.ChainID++
	default:
		log.Fatalf("unknown mode %q", mode)
	}
	sd.Layout = sharepop.LayoutPoP
	sd.Proofs = nil
	for i, id := range ids {
		sd.Proofs = append(sd.Proofs, sharepoptest.Sign(&shareSKs[i], reg, id, sd.EncryptedKeys[i]))
	}
	if mode == "pop-swapped" {
		sd.Proofs[0], sd.Proofs[1] = sd.Proofs[1], sd.Proofs[0]
	}

	// A valid payload must verify locally before it is submitted.
	if mode == "pop" {
		must(sharepop.CheckEncodings(validatorPK, sd))
		must(sharepop.VerifyProofs(reg, ids, sd))
	}
	return sharepoptest.Bytes(sd)
}

// loadOperatorKeys maps each operator's base64 public key (the keyshares' operatorKey) to its RSA key.
func loadOperatorKeys(dir string) map[string]keys.OperatorPrivateKey {
	dirs, err := filepath.Glob(filepath.Join(dir, "operator-*"))
	must(err)
	out := make(map[string]keys.OperatorPrivateKey, len(dirs))
	for _, d := range dirs {
		priv, err := os.ReadFile(filepath.Join(d, "unencrypted_private_key.txt"))
		must(err)
		pk, err := keys.PrivateKeyFromString(strings.TrimSpace(string(priv)))
		must(err)
		pub, err := pk.Public().Base64()
		must(err)
		out[pub] = pk
	}
	if len(out) == 0 {
		log.Fatalf("no operator keys in %s", dir)
	}
	return out
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
