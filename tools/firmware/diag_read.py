"""
Bounded, read-only client for the stock Lithe V2 diagnostic dispatcher.

The dispatcher is the unauthenticated root command channel on TCP/23 that
startup.sh launches. It has no TLS and no login, leaks handler children and
becomes intermittent, so it is an excluded diagnostic route rather than a
supported maintenance channel. This client keeps every use to one command per
connection, refuses obvious write/destructive commands by default, and never
sends anything except the exact command line plus CRLF.

See docs/DIAGNOSTIC-SHELL-HANDOFF.md for the protocol, guardrails and the
measured state of the units.
"""

import argparse
import shlex
import socket
import sys
import time
from pathlib import Path


BANNER = b"CONNECTED!!"
DEFAULT_PORT = 23
DEFAULT_IDLE_SECONDS = 1.2
DEFAULT_TIMEOUT_SECONDS = 20.0
DEFAULT_SPACING_SECONDS = 2.5
DEFAULT_MAX_BYTES = 4 * 1024 * 1024

SHELL_METACHARACTERS = (";", "&&", "||", ">", "<", "`", "$(")

# First word of a pipeline segment (after an optional busybox prefix).
DENIED_COMMANDS = frozenset(
    {
        "reboot",
        "poweroff",
        "halt",
        "shutdown",
        "mount",
        "umount",
        "flash_image",
        "flash_erase",
        "nandwrite",
        "mtd_debug",
        "dd",
        "cp",
        "mv",
        "rm",
        "mkdir",
        "rmdir",
        "ln",
        "chmod",
        "chown",
        "setprop",
        "insmod",
        "rmmod",
        "modprobe",
        "kill",
        "killall",
        "start",
        "stop",
        "svc",
        "wget",
        "curl",
        "nc",
        "netcat",
        "telnet",
        "socat",
        "update",
        "upgrade",
        "install",
        "mkfs",
        "fsck",
        "fw_setenv",
        "passwd",
        "adduser",
    }
)

READ_COMMANDS = frozenset(
    {"cat", "head", "tail", "strings", "hexdump", "od", "xxd", "base64", "grep"}
)

DENIED_ARGUMENTS = ("-exec", "-delete", "-ok")

DENIED_READ_PATHS = (
    "/factory",
    "/lsync/factory",
    "client.key",
    "client.crt",
    ".key",
    ".crt",
)


class BlockedCommand(ValueError):
    """Raised when a command is not clearly read-only."""


def check_read_only(command):
    """Return normally when the command looks read-only, else raise."""
    text = command.strip()
    if not text:
        raise BlockedCommand("empty command")
    for metacharacter in SHELL_METACHARACTERS:
        if metacharacter in text:
            raise BlockedCommand(
                f"refusing shell metacharacter {metacharacter!r}; one simple command per call"
            )
    for segment in text.split("|"):
        try:
            words = shlex.split(segment)
        except ValueError as exc:
            raise BlockedCommand(f"unparsable command segment: {exc}") from exc
        if not words:
            continue
        name = Path(words[0]).name
        if name == "busybox" and len(words) > 1:
            name = Path(words[1]).name
        if name in DENIED_COMMANDS:
            raise BlockedCommand(f"refusing non-read-only command {name!r}")
        for argument in words[1:]:
            if argument in DENIED_ARGUMENTS:
                raise BlockedCommand(f"refusing argument {argument!r}")
        if name in READ_COMMANDS:
            for argument in words[1:]:
                lowered = argument.lower()
                if any(marker in lowered for marker in DENIED_READ_PATHS):
                    raise BlockedCommand(
                        f"refusing to read device secrets or factory data: {argument!r}"
                    )


def clean_output(command, raw):
    """Drop the echoed command, blank lines and the dispatcher prompt marker."""
    text = raw.decode("utf-8", "replace").replace("\r", "")
    echoed = command.strip()
    lines = []
    for line in text.split("\n"):
        stripped = line.strip()
        if not stripped:
            continue
        if stripped == echoed or stripped == ">":
            continue
        if stripped.startswith(">") and stripped[1:].strip() == echoed:
            continue
        lines.append(line)
    if lines and lines[0].startswith(">"):
        lines[0] = lines[0][1:]
    return "\n".join(lines)


def run_command(
    host,
    command,
    port=DEFAULT_PORT,
    idle=DEFAULT_IDLE_SECONDS,
    timeout=DEFAULT_TIMEOUT_SECONDS,
    max_bytes=DEFAULT_MAX_BYTES,
):
    """Send one command over a fresh connection and return its cleaned output.

    Returns None when the dispatcher never sent its banner.
    """
    with socket.create_connection((host, port), timeout=6.0) as connection:
        connection.settimeout(1.0)
        banner = b""
        started = time.time()
        while BANNER not in banner and time.time() - started < 5.0:
            try:
                chunk = connection.recv(256)
            except socket.timeout:
                if banner:
                    break
                continue
            if not chunk:
                break
            banner += chunk
        if BANNER not in banner:
            return None

        connection.sendall(command.encode() + b"\r\n")

        collected = b""
        last_data = time.time()
        started = time.time()
        while time.time() - started < timeout:
            try:
                chunk = connection.recv(8192)
            except socket.timeout:
                if time.time() - last_data >= idle:
                    break
                continue
            if not chunk:
                break
            collected += chunk
            last_data = time.time()
            if len(collected) >= max_bytes:
                collected = collected[:max_bytes] + b"\n[TRUNCATED]"
                break
    return clean_output(command, collected)


def nanddump_command(host, command, port=DEFAULT_PORT):
    """Stream a binary command result to stdout without decoding it."""
    with socket.create_connection((host, port), timeout=6.0) as connection:
        connection.settimeout(1.0)
        banner = b""
        started = time.time()
        while BANNER not in banner and time.time() - started < 5.0:
            try:
                chunk = connection.recv(256)
            except socket.timeout:
                continue
            if not chunk:
                break
            banner += chunk
        if BANNER not in banner:
            raise OSError("dispatcher did not send its banner")
        connection.sendall(command.encode() + b"\r\n")
        output = sys.stdout.buffer
        while True:
            try:
                chunk = connection.recv(65536)
            except socket.timeout:
                break
            if not chunk:
                break
            output.write(chunk)
        output.flush()


def load_commands(parser, args):
    commands = list(args.command or [])
    if args.commands_file:
        try:
            lines = args.commands_file.read_text(encoding="utf-8").splitlines()
        except OSError as exc:
            parser.error(str(exc))
        commands.extend(
            line.strip()
            for line in lines
            if line.strip() and not line.lstrip().startswith("#")
        )
    if not commands:
        parser.error("supply --command and/or --commands-file")
    return commands


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("host", help="speaker LAN address")
    parser.add_argument("--command", action="append", metavar="CMD")
    parser.add_argument("--commands-file", type=Path)
    parser.add_argument("--port", type=int, default=DEFAULT_PORT)
    parser.add_argument("--idle", type=float, default=DEFAULT_IDLE_SECONDS)
    parser.add_argument("--timeout", type=float, default=DEFAULT_TIMEOUT_SECONDS)
    parser.add_argument("--spacing", type=float, default=DEFAULT_SPACING_SECONDS)
    parser.add_argument("--max-bytes", type=int, default=DEFAULT_MAX_BYTES)
    parser.add_argument(
        "--binary",
        action="store_true",
        help="write the single command's raw bytes to stdout (for saved images)",
    )
    parser.add_argument(
        "--allow-writes",
        action="store_true",
        help="bypass the read-only guard; requires an explicit owner decision",
    )
    args = parser.parse_args()

    commands = load_commands(parser, args)
    if args.binary and len(commands) != 1:
        parser.error("--binary accepts exactly one command")

    if not args.allow_writes:
        for command in commands:
            try:
                check_read_only(command)
            except BlockedCommand as exc:
                parser.error(str(exc))
    elif args.binary:
        parser.error("--binary is a read-only streaming mode")

    if args.binary:
        try:
            nanddump_command(args.host, commands[0], args.port)
        except OSError as exc:
            parser.error(str(exc))
        return 0

    failures = 0
    for index, command in enumerate(commands):
        if index:
            time.sleep(args.spacing)
        print(f"\n===== CMD: {command}")
        try:
            result = run_command(
                args.host,
                command,
                port=args.port,
                idle=args.idle,
                timeout=args.timeout,
                max_bytes=args.max_bytes,
            )
        except OSError as exc:
            print(f"[connection error] {exc}")
            failures += 1
            continue
        if result is None:
            print("[no banner] dispatcher did not answer; back off before retrying")
            failures += 1
        elif not result.strip():
            print("[empty output] command may have been dropped or filtered")
            failures += 1
        else:
            print(result)
        print("===== END")
    return 0 if failures == 0 else 2


if __name__ == "__main__":
    sys.exit(main())
