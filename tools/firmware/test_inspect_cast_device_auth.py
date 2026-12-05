"""Synthetic channel-binding regressions; no owned-device identity fixtures."""

from datetime import datetime, timedelta, timezone
import hashlib
import unittest

from cryptography import x509
from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding, rsa
from cryptography.x509.oid import NameOID

import inspect_cast_device_auth as auth


def vi(n):
    result = bytearray()
    while n > 127:
        result.append((n & 127) | 128)
        n >>= 7
    result.append(n)
    return bytes(result)


def number(n, v):
    return vi(n << 3) + vi(v)


def blob(n, v):
    return vi((n << 3) | 2) + vi(len(v)) + v


def certificate(key, name, issuer, signing_key, now):
    return (x509.CertificateBuilder().subject_name(x509.Name([
        x509.NameAttribute(NameOID.COMMON_NAME, name)])).issuer_name(issuer)
        .public_key(key.public_key()).serial_number(x509.random_serial_number())
        .not_valid_before(now - timedelta(hours=1))
        .not_valid_after(now + timedelta(days=1)).sign(signing_key, hashes.SHA256()))


class AuthTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.now = datetime.now(timezone.utc)
        cls.root_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        cls.leaf_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "synthetic-root")])
        cls.root = certificate(cls.root_key, "synthetic-root", name, cls.root_key, cls.now)
        cls.leaf = certificate(cls.leaf_key, "synthetic-leaf", name, cls.root_key, cls.now)
        cls.tls = certificate(cls.leaf_key, "synthetic-tls", name, cls.root_key, cls.now)
        cls.nonce = b"0123456789abcdef"
        cls.der = staticmethod(lambda c: c.public_bytes(serialization.Encoding.DER))

    def payload(self, nonce=None, tls=None):
        nonce = self.nonce if nonce is None else nonce
        tls = self.der(self.tls) if tls is None else tls
        signature = self.leaf_key.sign(nonce + tls, padding.PKCS1v15(), hashes.SHA256())
        return blob(2, blob(1, signature) + blob(2, self.der(self.leaf)) +
                    number(4, 1) + blob(5, nonce) + number(6, 1))

    def inspect(self, payload=None, **kw):
        args = dict(payload=self.payload() if payload is None else payload,
                    nonce=self.nonce, tls_der=self.der(self.tls),
                    expected_leaf=self.der(self.leaf), root=self.der(self.root), now=self.now)
        args.update(kw)
        return auth.inspect(**args)

    def test_matching_signature_is_scoped_proof(self):
        result = self.inspect()
        self.assertTrue(result["key_possession_signature_verified"])
        self.assertFalse(result["replacement_signer_implemented"])
        self.assertFalse(result["cast_policy_and_revocation_verified"])

    def test_rejects_replay_and_wrong_leaf(self):
        with self.assertRaises(ValueError):
            self.inspect(nonce=b"x" * 16)
        with self.assertRaises(ValueError):
            self.inspect(expected_leaf=self.der(self.tls))

    def test_rejects_unbound_tls_and_wrong_root(self):
        with self.assertRaises(InvalidSignature):
            self.inspect(tls_der=self.der(self.root))
        with self.assertRaises(ValueError):
            self.inspect(root=self.der(self.tls))

    def test_rejects_expired_chain(self):
        with self.assertRaises(ValueError):
            self.inspect(now=self.now + timedelta(days=2))

    def test_rejects_duplicate_and_truncated_fields(self):
        for data in [b"\x12\x80", b"\x12\xff", self.payload() * 2, b"\x00", b"\xff" * 12]:
            with self.subTest(data_size=len(data)), self.assertRaises(ValueError):
                self.inspect(payload=data)

    def crl(self, revoked=b"", begin=None, end=None):
        begin = int(self.now.timestamp()) - 60 if begin is None else begin
        end = int(self.now.timestamp()) + 60 if end is None else end
        tbs = number(1, 0) + number(2, begin) + number(3, end) + revoked
        signature = self.root_key.sign(tbs, padding.PKCS1v15(), hashes.SHA256())
        return blob(1, blob(1, tbs) + blob(2, self.der(self.root)) + blob(3, signature))

    def inspect_crl(self, payload):
        return auth.inspect_crl(payload, self.der(self.root), [self.leaf, self.root], self.now)

    def test_current_signed_crl_and_expiry(self):
        self.assertTrue(self.inspect_crl(self.crl())["chain_not_revoked_in_supplied_crl"])
        with self.assertRaises(ValueError):
            self.inspect_crl(self.crl(begin=1, end=2))

    def test_rejects_revoked_key_and_serial_range(self):
        digest = hashlib.sha256(self.leaf_key.public_key().public_bytes(
            serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo)).digest()
        with self.assertRaises(ValueError):
            self.inspect_crl(self.crl(blob(4, digest)))
        # A separate small-serial certificate tests Cast's uint64 range mechanism.
        leaf = (x509.CertificateBuilder().subject_name(self.leaf.subject)
                .issuer_name(self.root.subject).public_key(self.leaf_key.public_key())
                .serial_number(42).not_valid_before(self.now - timedelta(hours=1))
                .not_valid_after(self.now + timedelta(hours=1)).sign(self.root_key, hashes.SHA256()))
        issuer = hashlib.sha256(self.root_key.public_key().public_bytes(
            serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo)).digest()
        revoked = blob(5, blob(1, issuer) + number(2, 40) + number(3, 50))
        with self.assertRaises(ValueError):
            auth.inspect_crl(self.crl(revoked), self.der(self.root), [leaf, self.root], self.now)

    def test_rejects_tampered_crl_signature(self):
        data = bytearray(self.crl())
        data[-1] ^= 1
        with self.assertRaises(InvalidSignature):
            self.inspect_crl(bytes(data))


if __name__ == "__main__":
    unittest.main()
