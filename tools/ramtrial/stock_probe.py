"""Read-only published stock-service observations; never sends control commands."""
import argparse
from datetime import datetime, timezone
import hashlib
import ipaddress
import json
from pathlib import Path
import socket
from urllib.parse import urlsplit
from urllib.request import build_opener, HTTPRedirectHandler, ProxyHandler, Request
import xml.etree.ElementTree as ET

PATHS = ("/RenderingControl.xml", "/AVTransport.xml", "/ConnectionManager.xml", "/QPlay.xml")
LIMIT = 65536


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise ValueError("stock probe refuses redirects")


def validate_origin(origin):
    u = urlsplit(origin)
    address = ipaddress.IPv4Address(u.hostname or "")
    allowed = [ipaddress.IPv4Network(n) for n in ("10.0.0.0/8", "172.16.0.0/12", "192.0.2.0/16", "127.0.0.0/8")]
    if (u.scheme != "http" or u.port != 38400 or u.username is not None or u.password is not None
            or u.path or u.query or u.fragment or not any(address in n for n in allowed)):
        raise ValueError("supply an explicit local IPv4 stock origin on HTTP port 38400, without credentials/path")
    return str(address)


def observe(origin):
    host = validate_origin(origin)
    opener = build_opener(ProxyHandler({}), NoRedirect())
    observations = {}
    for path in PATHS:
        try:
            req = Request(origin + path, headers={"Accept": "application/xml,text/xml"}, method="GET")
            with opener.open(req, timeout=3) as response:
                data = response.read(LIMIT + 1)
                if response.status != 200 or len(data) > LIMIT:
                    raise ValueError("unexpected status or oversized descriptor")
                root = ET.fromstring(data)
                if root.tag.split("}")[-1] != "scpd":
                    raise ValueError("response is not a UPnP service descriptor")
            observations[path] = {"status": "observed", "bytes": len(data), "sha256": hashlib.sha256(data).hexdigest()}
        except Exception as exc:
            # Do not save payloads, URLs/identities or exception text in receipts.
            observations[path] = {"status": "unavailable", "error_type": type(exc).__name__}
    ports = {}
    for name, port in [("airplay_listener", 7000), ("cast_listener", 8009)]:
        try:
            with socket.create_connection((host, port), timeout=2):
                ports[name] = "reachable"
        except OSError:
            ports[name] = "unreachable"
    return {"schema_version": 1, "utc": datetime.now(timezone.utc).isoformat(),
            "target_fingerprint": hashlib.sha256(origin.encode()).hexdigest(),
            "scope": "published descriptor GETs and TCP connect/close only",
            "settings_or_playback_changed": False, "descriptors": observations, "listeners": ports,
            "playback_or_pairing_verified": False}


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--origin", required=True)
    p.add_argument("--output", required=True, type=Path)
    args = p.parse_args()
    try:
        result = observe(args.origin)
        with args.output.open("x", encoding="utf-8") as out:
            json.dump(result, out, indent=2)
            out.write("\n")
    except (OSError, ValueError) as exc:
        p.error(str(exc))
    print("Saved read-only stock observations; this is not a playback test.")


if __name__ == "__main__":
    main()
