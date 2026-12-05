"""Offline Cast device-auth proof inspection; never opens a network connection.

Inputs are private captured protobuf payloads, a fresh challenge nonce, the
actual TLS peer certificate, an expected owned-device leaf and a trusted root.
This checks key possession, channel binding and ordered certificate signatures/
dates. It does not implement Cast policy, revocation or playback qualification.
Requires cryptography. Keep inputs and unique identity outside Git.
"""

import argparse
from datetime import datetime, timezone
import hashlib
import json
from pathlib import Path

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding, rsa


MAX_PAYLOAD = 65536


def varint(data, pos):
    value = 0
    for shift in range(0, 70, 7):
        if pos >= len(data):
            raise ValueError("truncated protobuf varint")
        byte = data[pos]
        pos += 1
        if shift == 63 and byte > 1:
            raise ValueError("oversized protobuf varint")
        value |= (byte & 127) << shift
        if byte < 128:
            return value, pos
    raise ValueError("oversized protobuf varint")


def fields(data):
    if len(data) > MAX_PAYLOAD:
        raise ValueError("oversized protobuf payload")
    result = {}
    pos = 0
    while pos < len(data):
        tag, pos = varint(data, pos)
        number, wire = tag >> 3, tag & 7
        if number == 0:
            raise ValueError("invalid protobuf field")
        if wire == 0:
            value, pos = varint(data, pos)
        elif wire in (1, 2, 5):
            size = {1: 8, 5: 4}.get(wire)
            if wire == 2:
                size, pos = varint(data, pos)
            if size > len(data) - pos:
                raise ValueError("truncated protobuf field")
            value = data[pos:pos + size]
            pos += size
        else:
            raise ValueError("unsupported protobuf wire type")
        result.setdefault(number, []).append((wire, value))
    return result


def one(values, number, wire, default=None):
    entries = values.get(number, [])
    if not entries and default is not None:
        return default
    if len(entries) != 1 or entries[0][0] != wire:
        raise ValueError("missing, duplicate or wrongly typed protobuf field")
    return entries[0][1]


def load_cert(data):
    if data.startswith(b"-----BEGIN"):
        return x509.load_pem_x509_certificate(data)
    return x509.load_der_x509_certificate(data)


def inspect(payload, nonce, tls_der, expected_leaf, root, now=None):
    if len(nonce) != 16:
        raise ValueError("expected a fresh 16-byte challenge nonce")
    message = fields(payload)
    if 1 in message or 3 in message:
        raise ValueError("device returned challenge/error instead of response")
    response = fields(one(message, 2, 2))
    signature = one(response, 1, 2)
    leaf = load_cert(one(response, 2, 2))
    intermediates = response.get(3, [])
    if len(intermediates) > 6 or any(wire != 2 for wire, _ in intermediates):
        raise ValueError("invalid intermediate certificate list")
    chain = [leaf] + [load_cert(value) for _, value in intermediates]
    if one(response, 4, 0, 1) != 1 or one(response, 6, 0, 0) != 1:
        raise ValueError("response did not use requested PKCS1/SHA256")
    if one(response, 5, 2) != nonce:
        raise ValueError("response nonce does not match fresh challenge")
    if leaf.public_bytes(serialization.Encoding.DER) != load_cert(expected_leaf).public_bytes(serialization.Encoding.DER):
        raise ValueError("response leaf is not the expected owned-device identity")
    root_cert = load_cert(root)
    now = now or datetime.now(timezone.utc)
    for cert in chain + [root_cert]:
        if not cert.not_valid_before_utc <= now <= cert.not_valid_after_utc:
            raise ValueError("certificate is outside its validity interval")
    for child, parent in zip(chain, chain[1:] + [root_cert]):
        child.verify_directly_issued_by(parent)
    tls_cert = load_cert(tls_der)
    tls_valid = tls_cert.not_valid_before_utc <= now <= tls_cert.not_valid_after_utc
    tls_lifetime_ok = (tls_cert.not_valid_after_utc - now).total_seconds() <= 4 * 86400
    key = leaf.public_key()
    if not isinstance(key, rsa.RSAPublicKey):
        raise ValueError("expected RSA device-auth key")
    key.verify(signature, nonce + tls_der, padding.PKCS1v15(), hashes.SHA256())
    return {
        "key_possession_signature_verified": True,
        "fresh_nonce_matched": True,
        "actual_tls_certificate_bound": True,
        "expected_owned_device_leaf_matched": True,
        "ordered_certificate_signature_links_verified": len(chain),
        "chain_dates_valid": True,
        "tls_dates_valid": tls_valid,
        "tls_remaining_lifetime_within_four_days": tls_lifetime_ok,
        "crl_present": bool(response.get(7)),
        "cast_policy_and_revocation_verified": False,
        "replacement_signer_implemented": False,
        "private_key_extracted": False,
        "playback_verified": False,
    }


def bounded(path):
    with path.open("rb") as source:
        data = source.read(MAX_PAYLOAD + 1)
    if len(data) > MAX_PAYLOAD:
        raise ValueError("input exceeds size limit")
    return data


def inspect_crl(payload, root, device_chain, now=None):
    """Check version-0 Cast CRL signatures/dates and this supplied chain.

    This is not an implementation of the complete upstream trust-store policy.
    root must be the independently trusted public Cast CRL root, not a root
    supplied by the unauthenticated peer. No list is downloaded by this tool.
    """
    now = now or datetime.now(timezone.utc)
    anchor = load_cert(root)
    if not anchor.not_valid_before_utc <= now <= anchor.not_valid_after_utc:
        raise ValueError("CRL root is outside its validity interval")
    bundle = fields(payload).get(1, [])
    if not 1 <= len(bundle) <= 8:
        raise ValueError("invalid CRL bundle count")
    hashes_in_chain = [hashlib.sha256(c.public_key().public_bytes(
        serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo)).digest()
        for c in device_chain]
    for wire, encoded in bundle:
        if wire != 2:
            raise ValueError("invalid CRL entry")
        crl = fields(encoded)
        signed = one(crl, 1, 2)
        tbs = fields(signed)
        if one(tbs, 1, 0, 0) != 0:
            continue
        signer = load_cert(one(crl, 2, 2))
        signer.verify_directly_issued_by(anchor)
        if not signer.not_valid_before_utc <= now <= signer.not_valid_after_utc:
            raise ValueError("CRL signer is outside its validity interval")
        signer.public_key().verify(one(crl, 3, 2), signed,
                                   padding.PKCS1v15(), hashes.SHA256())
        begin, end = one(tbs, 2, 0), one(tbs, 3, 0)
        if not begin <= now.timestamp() <= end:
            raise ValueError("supplied CRL has expired or is not yet valid")
        revoked = tbs.get(4, [])
        if any(w != 2 or len(v) != 32 for w, v in revoked):
            raise ValueError("invalid revoked SPKI hash")
        if any(h in {v for _, v in revoked} for h in hashes_in_chain):
            raise ValueError("device chain public key is revoked")
        ranges = tbs.get(5, [])
        for range_wire, encoded_range in ranges:
            if range_wire != 2:
                raise ValueError("invalid revocation range")
            entry = fields(encoded_range)
            issuer, first, last = one(entry, 1, 2), one(entry, 2, 0), one(entry, 3, 0)
            if len(issuer) != 32 or first > last:
                raise ValueError("invalid revocation range bounds")
            for i in range(1, len(device_chain)):
                serial = device_chain[i - 1].serial_number
                if hashes_in_chain[i] == issuer and 0 < serial < 2**64 and first <= serial <= last:
                    raise ValueError("device chain certificate serial is revoked")
        return {"supplied_crl_signature_verified": True,
                "crl_signer_signature_to_trusted_root_verified": True,
                "supplied_crl_current": True, "chain_not_revoked_in_supplied_crl": True,
                "valid_until_utc": datetime.fromtimestamp(end, timezone.utc).isoformat(),
                "complete_cast_trust_policy_implemented": False}
    raise ValueError("no supported CRL version")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("payload", "nonce", "tls", "expected-leaf", "root"):
        parser.add_argument("--" + name, required=True, type=Path)
    args = parser.parse_args()
    result = inspect(*(bounded(getattr(args, name)) for name in
                       ("payload", "nonce", "tls", "expected_leaf", "root")))
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
