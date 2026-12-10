#!/usr/bin/env python3
"""Generates vectors.json, the known-answer vectors for package sharepop.

Independent of the Go code: the preimage is built here field by field from its layout, tag || chainId ||
contract || owner || nonce || PK || PK_i || o_i || keccak256(Enc_i), the hash is pycryptodome's
Keccak-256 and BLS is py_ecc, not herumi. Every input is fixed, so the output
is byte-identical on every run.

    python3 -m venv venv && venv/bin/pip install py_ecc pycryptodome
    venv/bin/python eth/sharepop/testdata/gen_vectors.py > eth/sharepop/testdata/vectors.json

Generated with py_ecc 8.0.0 and pycryptodome 4.6.0 (Python 3.10).
"""

import hashlib
import json
import struct
import sys

from Crypto.Hash import keccak
from py_ecc.bls import G2Basic, G2ProofOfPossession as bls
from py_ecc.bls.point_compression import compress_G1, compress_G2, modular_squareroot_in_FQ2
from py_ecc.fields import optimized_bls12_381_FQ as FQ, optimized_bls12_381_FQ2 as FQ2
from py_ecc.optimized_bls12_381 import (
    b,
    b2,
    curve_order as R,
    field_modulus as P,
    is_inf,
    is_on_curve,
    multiply,
)

TAG = b"SSV_SHARE_POP_V1"
POW_2_381 = 1 << 381


def keccak256(data: bytes) -> bytes:
    h = keccak.new(digest_bits=256)
    h.update(data)
    return h.digest()


def secret(label: str) -> int:
    """A fixed, valid secret key derived from a label."""
    return int.from_bytes(hashlib.sha256(b"sharepop-kat/" + label.encode()).digest(), "big") % R


def expand(label: str, n: int) -> bytes:
    """n deterministic bytes derived from a label."""
    out = b""
    counter = 0
    while len(out) < n:
        out += hashlib.sha256(label.encode() + struct.pack(">I", counter)).digest()
        counter += 1
    return out[:n]


def addr(hexstr: str) -> bytes:
    b_ = bytes.fromhex(hexstr[2:] if hexstr.startswith("0x") else hexstr)
    assert len(b_) == 20
    return b_


def g1_bytes(z: int) -> bytes:
    return z.to_bytes(48, "big")


def g2_bytes(z) -> bytes:
    return z[0].to_bytes(48, "big") + z[1].to_bytes(48, "big")


def preimage(chain_id, contract, owner, nonce, pk, share_pk, operator_id, enc) -> bytes:
    """The preimage layout, field by field."""
    assert len(contract) == 20 and len(owner) == 20 and len(pk) == 48 and len(share_pk) == 48
    assert len(enc) == 256 and 0 <= nonce < 1 << 16
    out = (
        TAG  # 16, ASCII, no NUL
        + struct.pack(">Q", chain_id)  # 8, uint64 BE
        + contract  # 20, raw
        + owner  # 20, raw
        + struct.pack(">H", nonce)  # 2, uint16 BE
        + pk  # 48
        + share_pk  # 48
        + struct.pack(">Q", operator_id)  # 8, uint64 BE
        + keccak256(enc)  # 32
    )
    assert len(out) == 202
    return out


OWNER = "0xe25583099ba105d9ec0a67f5ae86d90e50036425"
MINI_CONTRACT = "0xBFfF570853d97636b78ebf262af953308924D3D8"
MAINNET_CONTRACT = "0xDD9BC35aE942eF0cFa76930954a156B3fF30a4E1"
HOODI_CONTRACT = "0x58410Bef803ECd7E63B23664C586A6DB72DAf59c"

CASES = [
    # name, chainId, contract, owner, earlier ValidatorAdded events of the owner, operator id
    ("basic", 3151908, MINI_CONTRACT, OWNER, 7, 11),
    ("nonce_max", 3151908, MINI_CONTRACT, OWNER, 65535, 22),
    ("nonce_wrapped", 3151908, MINI_CONTRACT, OWNER, 65537, 33),  # 65537 mod 2^16 = 1
    ("mainnet", 1, MAINNET_CONTRACT, OWNER, 0, 1),
    ("hoodi", 560048, HOODI_CONTRACT, "0x0000000000000000000000000000000000000001", 3, 4),
    ("large_operator_id", 560048, HOODI_CONTRACT, OWNER, 12, (1 << 40) + 3),
]


def vector(name, chain_id, contract, owner, earlier_events, operator_id):
    sk_i = secret(name + "/share")
    sk = secret(name + "/validator")
    pk = bls.SkToPk(sk)
    share_pk = bls.SkToPk(sk_i)
    enc = expand(name + "/enc", 256)
    nonce = earlier_events % (1 << 16)
    pre = preimage(chain_id, addr(contract), addr(owner), nonce, pk, share_pk, operator_id, enc)
    digest = keccak256(pre)
    sig = bls.Sign(sk_i, digest)
    assert bls.Verify(share_pk, digest, sig)
    return {
        "name": name,
        "chain_id": chain_id,
        "contract": contract,
        "owner": owner,
        "earlier_validator_added_events": earlier_events,
        "nonce": nonce,
        "validator_secret_key": sk.to_bytes(32, "big").hex(),
        "validator_public_key": pk.hex(),
        "share_secret_key": sk_i.to_bytes(32, "big").hex(),
        "share_public_key": share_pk.hex(),
        "operator_id": operator_id,
        "encrypted_key": enc.hex(),
        "preimage": pre.hex(),
        "digest": digest.hex(),
        "signature": sig.hex(),
    }


def wrong_ciphersuite_vectors(v):
    """Signatures over the basic vector that a correct verifier must reject."""
    sk_i = int(v["share_secret_key"], 16)
    pre = bytes.fromhex(v["preimage"])
    digest = bytes.fromhex(v["digest"])
    sha3 = hashlib.sha3_256(pre).digest()
    assert sha3 != digest
    return {
        "base": v["name"],
        # Same digest, NUL ciphersuite (BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_NUL_).
        "basic_ciphersuite_signature": G2Basic.Sign(sk_i, digest).hex(),
        # POP ciphersuite over SHA3-256(preimage) instead of Keccak-256(preimage).
        "sha3_digest": sha3.hex(),
        "sha3_digest_signature": bls.Sign(sk_i, sha3).hex(),
        # POP ciphersuite over the 202-byte preimage itself, unhashed.
        "unhashed_preimage_signature": bls.Sign(sk_i, pre).hex(),
    }


def g1_point_from_x(x: int):
    rhs = (x**3 + b.n) % P
    y = pow(rhs, (P + 1) // 4, P)
    if y * y % P != rhs:
        return None
    return (FQ(x), FQ(y), FQ.one())


def non_subgroup_g1():
    """The first x = 1, 2, ... on E(Fp) whose point is not in G1."""
    for x in range(1, 1000):
        pt = g1_point_from_x(x)
        if pt is None:
            continue
        assert is_on_curve(pt, b)
        if not is_inf(multiply(pt, R)):
            return x, g1_bytes(compress_G1(pt))
    raise AssertionError("no point found")


def non_subgroup_g2():
    """The first x = a + i, a = 0, 1, ... on E'(Fp2) whose point is not in G2."""
    for a in range(0, 1000):
        x = FQ2([a, 1])
        y = modular_squareroot_in_FQ2(x**3 + b2)
        if y is None:
            continue
        pt = (x, y, FQ2.one())
        assert is_on_curve(pt, b2)
        if not is_inf(multiply(pt, R)):
            return a, g2_bytes(compress_G2(pt))
    raise AssertionError("no point found")


def x_plus_p_g1():
    """A valid G1 key whose x < 2^381 - p, so x + p still fits the 381-bit field; and that encoding."""
    for i in range(1000):
        sk = secret(f"x-plus-p/g1/{i}")
        enc = bls.SkToPk(sk)
        z = int.from_bytes(enc, "big")
        x = z % POW_2_381
        if x + P < POW_2_381:
            return enc, g1_bytes(z + P)
    raise AssertionError("no key found")


def x_plus_p_g2():
    """A valid G2 signature whose x_im (first half) < 2^381 - p; and that encoding with x_im + p."""
    sk = secret("x-plus-p/g2")
    for i in range(1000):
        sig = bls.Sign(sk, f"x-plus-p/{i}".encode())
        z1 = int.from_bytes(sig[:48], "big")
        if (z1 % POW_2_381) + P < POW_2_381:
            return sig, (z1 + P).to_bytes(48, "big") + sig[48:]
    raise AssertionError("no signature found")


def x_re_plus_p_g2(sig: bytes) -> bytes:
    """x_re + p in the second half, which has no flag bits; fits 384 bits for any x_re < p."""
    z2 = int.from_bytes(sig[48:], "big")
    return sig[:48] + (z2 + P).to_bytes(48, "big")


def last_bit_flip(label_prefix: str, want_on_curve: bool):
    """A fixed key whose encoding, with the last bit of x flipped, is off the curve (want_on_curve
    False) or on the curve and outside G1 (want_on_curve True)."""
    for i in range(1000):
        enc = bls.SkToPk(secret(f"{label_prefix}/{i}"))
        flipped = bytearray(enc)
        flipped[47] ^= 1
        x = int.from_bytes(flipped, "big") % POW_2_381
        pt = g1_point_from_x(x)
        on_curve = pt is not None
        if on_curve != want_on_curve:
            continue
        if on_curve:
            assert not is_inf(multiply(pt, R)), "an on-curve flip landed in G1"
        return enc, bytes(flipped)
    raise AssertionError("no key found")


def negate_g1(enc: bytes) -> bytes:
    """The other point with the same x: the sign bit flipped. A different, valid key."""
    out = bytearray(enc)
    out[0] ^= 0x20
    return bytes(out)


def encodings():
    ns_g1_x, ns_g1 = non_subgroup_g1()
    ns_g2_a, ns_g2 = non_subgroup_g2()
    canon_g1, xp_g1 = x_plus_p_g1()
    canon_g2, xp_g2 = x_plus_p_g2()
    off_curve_key, off_curve = last_bit_flip("last-bit-flip/off-curve", False)
    on_curve_key, on_curve = last_bit_flip("last-bit-flip/on-curve", True)
    sign_key = bls.SkToPk(secret("sign-bit"))
    uncompressed_key = bytearray(sign_key)
    uncompressed_key[0] &= 0x7F
    return {
        "non_subgroup_g1": {"x": ns_g1_x, "encoding": ns_g1.hex()},
        "non_subgroup_g2": {"x_re": ns_g2_a, "x_im": 1, "encoding": ns_g2.hex()},
        "g1_x_plus_p": {"canonical": canon_g1.hex(), "encoding": xp_g1.hex()},
        "g2_x_im_plus_p": {"canonical": canon_g2.hex(), "encoding": xp_g2.hex()},
        "g2_x_re_plus_p": {"canonical": canon_g2.hex(), "encoding": x_re_plus_p_g2(canon_g2).hex()},
        "g1_infinity_nonzero_x": {"encoding": ("c0" + "00" * 46 + "01")},
        "g2_infinity_nonzero_x": {"encoding": ("c0" + "00" * 94 + "01")},
        "g1_infinity_sign_bit": {"encoding": ("e0" + "00" * 47)},
        "g2_infinity_sign_bit": {"encoding": ("e0" + "00" * 95)},
        "g1_uncompressed_flag_cleared": {"canonical": sign_key.hex(), "encoding": bytes(uncompressed_key).hex()},
        "g1_sign_bit_flipped": {"canonical": sign_key.hex(), "encoding": negate_g1(sign_key).hex()},
        "g1_last_bit_flip_off_curve": {"canonical": off_curve_key.hex(), "encoding": off_curve.hex()},
        "g1_last_bit_flip_on_curve_non_subgroup": {"canonical": on_curve_key.hex(), "encoding": on_curve.hex()},
    }


def main():
    vectors = [vector(*c) for c in CASES]
    out = {
        "comment": "Generated by gen_vectors.py with py_ecc and pycryptodome; do not edit by hand.",
        "ciphersuite": bls.DST.decode(),
        "vectors": vectors,
        "wrong_ciphersuite": wrong_ciphersuite_vectors(vectors[0]),
        "encodings": encodings(),
    }
    sys.stdout.write(json.dumps(out, indent=2) + "\n")


if __name__ == "__main__":
    main()
