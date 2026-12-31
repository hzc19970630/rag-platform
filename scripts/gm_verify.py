#!/usr/bin/env python3
"""Zero-dependency pure-Python GM/T 0004 (SM3), HMAC-SM3 and GM/T 0003 (SM2) verifier.

Used by scripts/verify_audit_export.py and scripts/verify_provo_export.py so
auditors can verify SM3 / HMAC-SM3 / SM2-SM3 compliance exports offline with
stock Python 3 and zero third-party packages.
"""
from __future__ import annotations

import base64
import hashlib
import hmac
import struct
from typing import Iterable, Optional

# --- GM/T 0004-2012 SM3 ---

_SM3_IV = (
    0x7380166F,
    0x4914B2B9,
    0x172442D7,
    0xDA8A0600,
    0xA96F30BC,
    0x163138AA,
    0xE38DEE4D,
    0xB0FB0E4E,
)

_T_J = [0x79CC4519 if j < 16 else 0x7A879D8A for j in range(64)]


def _rotl32(x: int, n: int) -> int:
    n &= 31
    return ((x << n) | (x >> (32 - n))) & 0xFFFFFFFF


def _p0(x: int) -> int:
    return x ^ _rotl32(x, 9) ^ _rotl32(x, 17)


def _p1(x: int) -> int:
    return x ^ _rotl32(x, 15) ^ _rotl32(x, 23)


def _sm3_compress(v: list[int], block: bytes) -> list[int]:
    w = list(struct.unpack(">16I", block))
    for j in range(16, 68):
        w.append(
            _p1(w[j - 16] ^ w[j - 9] ^ _rotl32(w[j - 3], 15))
            ^ _rotl32(w[j - 13], 7)
            ^ w[j - 6]
        )
    w1 = [w[j] ^ w[j + 4] for j in range(64)]

    a, b, c, d, e, f, g, h = v
    for j in range(64):
        rot_a12 = _rotl32(a, 12)
        ss1 = _rotl32((rot_a12 + e + _rotl32(_T_J[j], j)) & 0xFFFFFFFF, 7)
        ss2 = ss1 ^ rot_a12
        if j < 16:
            ff = a ^ b ^ c
            gg = e ^ f ^ g
        else:
            ff = (a & b) | (a & c) | (b & c)
            gg = (e & f) | ((~e & 0xFFFFFFFF) & g)
        tt1 = (ff + d + ss2 + w1[j]) & 0xFFFFFFFF
        tt2 = (gg + h + ss1 + w[j]) & 0xFFFFFFFF
        d = c
        c = _rotl32(b, 9)
        b = a
        a = tt1
        h = g
        g = _rotl32(f, 19)
        f = e
        e = _p0(tt2)

    return [
        v[0] ^ a,
        v[1] ^ b,
        v[2] ^ c,
        v[3] ^ d,
        v[4] ^ e,
        v[5] ^ f,
        v[6] ^ g,
        v[7] ^ h,
    ]


class SM3Hasher:
    """Streaming O(n)-time, O(1)-space GM/T 0004 SM3 hasher (hmac-compatible)."""

    name = "sm3"
    digest_size = 32
    block_size = 64

    def __init__(self, data: bytes = b"") -> None:
        self._v = list(_SM3_IV)
        self._buf = bytearray()
        self._total = 0
        if data:
            self.update(data)

    def update(self, data: bytes) -> None:
        if not data:
            return
        mv = memoryview(data)
        self._total += len(mv)
        if self._buf:
            need = 64 - len(self._buf)
            if len(mv) < need:
                self._buf.extend(mv)
                return
            self._buf.extend(mv[:need])
            self._v = _sm3_compress(self._v, bytes(self._buf))
            self._buf.clear()
            mv = mv[need:]
        offset = 0
        limit = len(mv) - 63
        while offset < limit:
            self._v = _sm3_compress(self._v, mv[offset : offset + 64].tobytes())
            offset += 64
        if offset < len(mv):
            self._buf.extend(mv[offset:])

    def copy(self) -> "SM3Hasher":
        cloned = SM3Hasher()
        cloned._v = list(self._v)
        cloned._buf = bytearray(self._buf)
        cloned._total = self._total
        return cloned

    def digest(self) -> bytes:
        v = list(self._v)
        buf = bytearray(self._buf)
        bit_len = self._total * 8
        buf.append(0x80)
        while len(buf) % 64 != 56:
            buf.append(0x00)
        buf.extend(struct.pack(">Q", bit_len))
        for offset in range(0, len(buf), 64):
            v = _sm3_compress(v, bytes(buf[offset : offset + 64]))
        return struct.pack(">8I", *v)

    def hexdigest(self) -> str:
        return self.digest().hex()


def sm3_digest(data: bytes) -> bytes:
    return SM3Hasher(data).digest()


def sm3_hexdigest(data: bytes) -> str:
    return SM3Hasher(data).hexdigest()


def hmac_sm3_hexdigest(key: bytes, data: bytes) -> str:
    return hmac.new(key, data, SM3Hasher).hexdigest()


# --- GM/T 0003-2012 SM2 Signature Verification (SM2 P-256 curve) ---

_SM2_P = 0xFFFFFFFEFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF00000000FFFFFFFFFFFFFFFF
_SM2_A = 0xFFFFFFFEFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF00000000FFFFFFFFFFFFFFFC
_SM2_B = 0x28E9FA9E9D9F5E344D5A9E4BCF6509A7F39789F515AB8F92DDBCBD414D940E93
_SM2_N = 0xFFFFFFFEFFFFFFFFFFFFFFFFFFFFFFFF7203DF6B21C6052B53BBF40939D54123
_SM2_GX = 0x32C4AE2C1F1981195F9904466A39C9948FE30BBFF2660BE1715A4589334C74C7
_SM2_GY = 0xBC3736A2F4F6779C59BDCEE36B692153D0A9877CC62A474002DF32E52139F0A0
_DEFAULT_UID = b"1234567812345678"


def _jac_double(pt: tuple[int, int, int]) -> tuple[int, int, int]:
    x1, y1, z1 = pt
    if z1 == 0 or y1 == 0:
        return (0, 1, 0)
    p = _SM2_P
    zz = (z1 * z1) % p
    # SM2 has a = p - 3, so 3*x1^2 + a*z1^4 = 3*(x1 - z1^2)*(x1 + z1^2).
    m = (3 * (x1 - zz) * (x1 + zz)) % p
    yy = (y1 * y1) % p
    s = (4 * x1 * yy) % p
    x3 = (m * m - 2 * s) % p
    y3 = (m * (s - x3) - 8 * yy * yy) % p
    z3 = (2 * y1 * z1) % p
    return (x3, y3, z3)


def _jac_add(p1: tuple[int, int, int], p2: tuple[int, int, int]) -> tuple[int, int, int]:
    x1, y1, z1 = p1
    x2, y2, z2 = p2
    if z1 == 0:
        return p2
    if z2 == 0:
        return p1
    p = _SM2_P
    z1z1 = (z1 * z1) % p
    z2z2 = (z2 * z2) % p
    u1 = (x1 * z2z2) % p
    u2 = (x2 * z1z1) % p
    s1 = (y1 * z2 * z2z2) % p
    s2 = (y2 * z1 * z1z1) % p
    if u1 == u2:
        if s1 != s2:
            return (0, 1, 0)
        return _jac_double(p1)
    h = (u2 - u1) % p
    r = (s2 - s1) % p
    hh = (h * h) % p
    hhh = (h * hh) % p
    v = (u1 * hh) % p
    x3 = (r * r - hhh - 2 * v) % p
    y3 = (r * (v - x3) - s1 * hhh) % p
    z3 = (h * z1 * z2) % p
    return (x3, y3, z3)


def _jac_mul(k: int, affine: tuple[int, int]) -> tuple[int, int, int]:
    if k <= 0:
        return (0, 1, 0)
    res = (0, 1, 0)
    addend = (affine[0], affine[1], 1)
    while k:
        if k & 1:
            res = _jac_add(res, addend)
        addend = _jac_double(addend)
        k >>= 1
    return res


def _to_affine(pt: tuple[int, int, int]) -> Optional[tuple[int, int]]:
    x, y, z = pt
    if z == 0:
        return None
    z_inv = pow(z, _SM2_P - 2, _SM2_P)
    z2 = (z_inv * z_inv) % _SM2_P
    z3 = (z2 * z_inv) % _SM2_P
    return ((x * z2) % _SM2_P, (y * z3) % _SM2_P)


def _is_on_curve(x: int, y: int) -> bool:
    if not (0 <= x < _SM2_P and 0 <= y < _SM2_P):
        return False
    return (y * y - (x * x * x + _SM2_A * x + _SM2_B)) % _SM2_P == 0


def parse_sm2_public_key(raw: str) -> tuple[int, int]:
    """Parse an SM2 public key from PEM (PKIX) or uncompressed hex (04||X||Y or X||Y)."""
    text = raw.strip().replace("\\n", "\n")
    if "-----BEGIN" in text:
        lines = [line.strip() for line in text.splitlines() if line.strip() and not line.startswith("-----")]
        der = base64.b64decode("".join(lines))
        # Locate the uncompressed 65-byte BIT STRING payload (0x03 0x42 0x00 0x04 <64B>).
        marker = b"\x03\x42\x00\x04"
        idx = der.find(marker)
        if idx < 0 or idx + 4 + 64 > len(der):
            raise ValueError("PEM public key does not contain an uncompressed SM2 point")
        point_bytes = der[idx + 4 : idx + 4 + 64]
    else:
        hex_str = text.lower()
        if hex_str.startswith("04") and len(hex_str) == 130:
            point_bytes = bytes.fromhex(hex_str[2:])
        elif len(hex_str) == 128:
            point_bytes = bytes.fromhex(hex_str)
        else:
            raise ValueError("SM2 public key must be PKIX PEM or 64/65-byte uncompressed hex")
    x = int.from_bytes(point_bytes[:32], "big")
    y = int.from_bytes(point_bytes[32:64], "big")
    if not _is_on_curve(x, y):
        raise ValueError("SM2 public key point is not on the GM/T 0003 P-256 curve")
    return (x, y)


def _decode_asn1_sm2_sig(sig: bytes) -> tuple[int, int]:
    if len(sig) < 8 or sig[0] != 0x30:
        raise ValueError("invalid ASN.1 SEQUENCE tag")
    seq_len = sig[1]
    pos = 2
    if seq_len & 0x80:
        nbytes = seq_len & 0x7F
        if nbytes == 0 or pos + nbytes > len(sig):
            raise ValueError("invalid ASN.1 SEQUENCE length")
        seq_len = int.from_bytes(sig[pos : pos + nbytes], "big")
        pos += nbytes
    if pos + seq_len != len(sig):
        raise ValueError("ASN.1 SEQUENCE length mismatch")

    def read_int(idx: int) -> tuple[int, int]:
        if idx + 2 > len(sig) or sig[idx] != 0x02:
            raise ValueError("expected ASN.1 INTEGER")
        ilen = sig[idx + 1]
        start = idx + 2
        end = start + ilen
        if ilen == 0 or end > len(sig):
            raise ValueError("invalid ASN.1 INTEGER length")
        if sig[start] & 0x80:
            raise ValueError("negative ASN.1 INTEGER in signature")
        return int.from_bytes(sig[start:end], "big"), end

    r, pos = read_int(pos)
    s, pos = read_int(pos)
    if pos != len(sig):
        raise ValueError("trailing bytes in ASN.1 signature")
    return r, s


def sm2_calculate_za(pub: tuple[int, int], uid: bytes = _DEFAULT_UID) -> bytes:
    x, y = pub
    entl = len(uid) * 8
    h = SM3Hasher()
    h.update(struct.pack(">H", entl))
    h.update(uid)
    for val in (_SM2_A, _SM2_B, _SM2_GX, _SM2_GY, x, y):
        h.update(val.to_bytes(32, "big"))
    return h.digest()


def verify_sm2_stream(
    pub_raw: str,
    chunks: Iterable[bytes],
    sig_hex: str,
    uid: bytes = _DEFAULT_UID,
) -> bool:
    """Verify a hex-encoded ASN.1 DER GM/T 0003 SM2-with-SM3 signature in O(1) memory."""
    try:
        pub = parse_sm2_public_key(pub_raw)
        sig_bytes = bytes.fromhex(sig_hex.strip())
        r, s = _decode_asn1_sm2_sig(sig_bytes)
    except Exception:
        return False
    if not (1 <= r < _SM2_N and 1 <= s < _SM2_N):
        return False
    t = (r + s) % _SM2_N
    if t == 0:
        return False
    h = SM3Hasher(sm2_calculate_za(pub, uid))
    for chunk in chunks:
        if chunk:
            h.update(chunk)
    e = int.from_bytes(h.digest(), "big")
    p1 = _jac_mul(s, (_SM2_GX, _SM2_GY))
    p2 = _jac_mul(t, pub)
    affine = _to_affine(_jac_add(p1, p2))
    if affine is None:
        return False
    x1, _ = affine
    return (e + x1) % _SM2_N == r


def verify_sm2_file(
    pub_raw: str,
    file_path: str,
    sig_hex: str,
    uid: bytes = _DEFAULT_UID,
    chunk_size: int = 65536,
) -> bool:
    """Stream a file from disk and verify its GM/T 0003 SM2-with-SM3 signature in O(1) memory."""
    def _chunks() -> Iterable[bytes]:
        with open(file_path, "rb") as fh:
            while True:
                buf = fh.read(chunk_size)
                if not buf:
                    break
                yield buf

    return verify_sm2_stream(pub_raw, _chunks(), sig_hex, uid=uid)


def verify_sm2_signature(pub_raw: str, message: bytes, sig_hex: str, uid: bytes = _DEFAULT_UID) -> bool:
    """Verify a hex-encoded ASN.1 DER GM/T 0003 SM2-with-SM3 signature."""
    return verify_sm2_stream(pub_raw, (message,), sig_hex, uid=uid)


def resolve_export_sign_alg(
    sign_alg: str,
    digest_alg: str,
    hmac_key: str = "",
    sm2_public_key: str = "",
) -> str:
    """Resolve 'auto'/empty signature algorithm to its concrete algorithm name."""
    resolved = (sign_alg or "").strip().lower()
    if resolved in ("", "auto"):
        if sm2_public_key:
            return "sm2-sm3"
        if hmac_key:
            return "hmac-sm3" if digest_alg == "sm3" else "hmac-sha256"
        return digest_alg
    return resolved


def _verify_chunks_for_alg(
    alg: str,
    chunks: Iterable[bytes],
    expected_sig_norm: str,
    hmac_key: str,
    sm2_public_key: str,
    precomputed_digest: Optional[tuple[str, bytes]] = None,
) -> tuple[bool, str]:
    if alg == "sm2-sm3":
        if not verify_sm2_stream(sm2_public_key, chunks, expected_sig_norm):
            return False, "export sm2-sm3 signature verification failed"
        return True, ""
    if alg == "hmac-sm3":
        mac = hmac.new(hmac_key.encode("utf-8"), digestmod=SM3Hasher)
        for chunk in chunks:
            if chunk:
                mac.update(chunk)
        computed = mac.hexdigest()
    elif alg == "hmac-sha256":
        mac = hmac.new(hmac_key.encode("utf-8"), digestmod=hashlib.sha256)
        for chunk in chunks:
            if chunk:
                mac.update(chunk)
        computed = mac.hexdigest()
    elif alg == "sm3":
        if precomputed_digest is not None and precomputed_digest[0] == "sm3":
            computed = precomputed_digest[1].hex()
        else:
            hasher = SM3Hasher()
            for chunk in chunks:
                if chunk:
                    hasher.update(chunk)
            computed = hasher.hexdigest()
    elif alg == "sha256":
        if precomputed_digest is not None and precomputed_digest[0] == "sha256":
            computed = precomputed_digest[1].hex()
        else:
            hasher = hashlib.sha256()
            for chunk in chunks:
                if chunk:
                    hasher.update(chunk)
            computed = hasher.hexdigest()
    else:
        return False, f"unsupported --sign-alg {alg!r}"

    if not hmac.compare_digest(computed, expected_sig_norm):
        return False, f"export signature mismatch: got {computed}, want {expected_sig_norm}"
    return True, ""


def verify_export_signature(
    *,
    expected_sig: str,
    sign_alg: str = "auto",
    digest_alg: str = "sha256",
    hmac_key: str = "",
    sm2_public_key: str = "",
    sig_version: str = "v2",
    payload: Optional[bytes] = None,
    file_path: Optional[str] = None,
    digest_bytes: Optional[bytes] = None,
    chunk_size: int = 65536,
) -> tuple[bool, str, str]:
    """Verify a compliance export signature in v2 (raw payload), v1 (legacy 32-byte digest), or auto mode.

    When file_path is supplied, v2 verification streams the file in chunk_size slices
    in O(1) memory for every algorithm including SM2-SM3.
    Returns (valid, matched_version, error_message).
    """
    digest_norm = (digest_alg or "sha256").strip().lower()
    if digest_norm not in ("sha256", "sm3"):
        return False, "", f"unsupported --digest-alg {digest_alg!r} (expected sha256 or sm3)"

    ver_norm = (sig_version or "v2").strip().lower()
    if ver_norm not in ("auto", "v2", "v1"):
        return False, "", f"unsupported --sig-version {sig_version!r} (expected auto, v2, or v1)"

    resolved_alg = resolve_export_sign_alg(sign_alg, digest_norm, hmac_key, sm2_public_key)
    if resolved_alg not in ("sha256", "hmac-sha256", "sm3", "hmac-sm3", "sm2-sm3"):
        return False, "", f"unsupported --sign-alg {resolved_alg!r}"
    if resolved_alg in ("sha256", "sm3") and (sm2_public_key or hmac_key):
        return (
            False,
            "",
            f"refusing unkeyed --sign-alg {resolved_alg!r} when verification key material is configured",
        )
    if resolved_alg == "sm2-sm3" and not sm2_public_key:
        return False, "", "--sm2-public-key is required to verify sm2-sm3 export signature"
    if resolved_alg in ("hmac-sha256", "hmac-sm3") and not hmac_key:
        return False, "", f"--hmac-key is required to verify {resolved_alg} signature"

    expected_norm = expected_sig.strip().lower()
    if not expected_norm:
        return False, "", "expected signature is empty"

    def _payload_chunks() -> Iterable[bytes]:
        if payload is not None:
            yield payload
            return
        if file_path is not None:
            with open(file_path, "rb") as fh:
                while True:
                    buf = fh.read(chunk_size)
                    if not buf:
                        break
                    yield buf
            return
        raise ValueError("either payload or file_path must be supplied")

    def _resolved_digest_bytes() -> bytes:
        if digest_bytes is not None:
            return digest_bytes
        hasher = SM3Hasher() if digest_norm == "sm3" else hashlib.sha256()
        for chunk in _payload_chunks():
            if chunk:
                hasher.update(chunk)
        return hasher.digest()

    precomputed = (digest_norm, digest_bytes) if digest_bytes is not None else None

    err_v2 = ""
    if ver_norm in ("v2", "auto"):
        ok_v2, err_v2 = _verify_chunks_for_alg(
            resolved_alg,
            _payload_chunks(),
            expected_norm,
            hmac_key,
            sm2_public_key,
            precomputed_digest=precomputed,
        )
        if ok_v2:
            return True, "v2", ""
        if ver_norm == "v2":
            return False, "", err_v2

    d_bytes = _resolved_digest_bytes()
    ok_v1, err_v1 = _verify_chunks_for_alg(
        resolved_alg,
        (d_bytes,),
        expected_norm,
        hmac_key,
        sm2_public_key,
    )
    if ok_v1:
        return True, "v1", ""
    if ver_norm == "auto":
        return False, "", f"v2 failed ({err_v2}); v1 fallback failed ({err_v1})"
    return False, "", err_v1
