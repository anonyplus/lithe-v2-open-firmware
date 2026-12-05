# Sole-owner bridge and reply correlation contract

P1 design and offline guard, 2 November 2026. This is not an enabled physical
backend. `control.New` still accepts only the simulated backend. No transport,
UART ownership change, C ABI, reset, handshake replay or speaker write is added.

## Ownership and evidence

One bridge actor must own the physical link, decoder, pending exchange and
monotonic deadlines. API, HA, app and receiver clients submit bounded typed work
to that actor; none open competing readers or write vendor service state. A Go
mutex does not exclude another process. Before physical cutover, identify every
vendor client and establish a reversible, tested ownership transfer that preserves
receiver startup, volume and source behavior. Keep native Cast/Spotify paths
until their dependencies are verified. A narrow C ABI must not expose arbitrary
shell, pointers, raw memory, reset or unvalidated command bytes through the API.

The future bridge reports separate evidence stages:

1. Accepted: intent retained and validated; no dispatch implied.
2. Dispatch attempted: record which complete or partial bytes were written and
   whether a write could have reached the peer. Handle short writes using the
   remaining slice and the same absolute deadline. Never resend an uncertain
   prefix or whole command automatically.
3. Field observation: a complete, valid getter frame reports a logical value.
4. Command confirmation: requires a demonstrated causal boundary in addition to
   a value match. The current legacy wire observations do not supply one.
5. Physical effect: separate DSP/radio/audio measurement, never inferred from a
   logical readback or transport availability.

An error after possible dispatch is `outcome_unknown`. Cancellation does not undo
a device write. A mismatch can be a useful actual observation while the requested
command has failed. Unknown outcomes are not automatically retried. Desired state
retains intent; a missing reply retains the last reported value and marks it stale.

## Why local tickets cannot establish causality

Observed V2 inner settings replies identify a field/value and contain no echoed
transaction ID. A delayed reply from an earlier getter can be byte-for-byte equal
to a new reply. Local generation/sequence numbers fence queued callbacks from an
old reader; they are not sent to the MCU. Closing/reopening TCP or clearing a local
decoder does not prove the UART, MCU or vendor queue discarded earlier work.
A quiet interval is not a causal barrier without a proven maximum response time.

The original startup-handshake finding is a hypothesis from an inferred MCU model.
It is not permission to replay a handshake or reset the physical MCU. No blind
recovery operation can serve as a claimed barrier.

## Implemented offline session guard

`internal/legacy/session.go` wraps the pure inner decoder (and, via
`NewOuterSession`, the 10-byte outer UART Mailbox 112 + CRC-16/XMODEM decoder in
`internal/legacy/envelope.go`). The owner supplies a nonzero local generation,
monotonic times and one expected getter field. One exchange is permitted per
Session. There is no rearm/reset operation.
The future owner must allocate increasing generations without reuse during a
process lifetime and fence cross-process callbacks with the boot ID. NewSession
does not maintain a global registry or prove that a caller chose a unique number.

- Incomplete frames remain bounded by the existing decoder limits.
- Wrong-generation/sequence callbacks are rejected without touching active bytes.
- Deadline comparison occurs before parsing, including at the exact deadline.
- Cancellation, timeout, corruption, echo, wrong field, invalid value or extra
  complete/partial frames seal the session. It never scans ahead for a convenient
  matching frame after corruption.
- A valid field observation seals the session too. Duplicate replies cannot
  satisfy a second operation on the same object.
- Results always carry `evidence:field_match_only` (or
  `evidence:outer_crc_and_field_match` in `NewOuterSession`) and
  `command_confirmed:false`. A new object does not upgrade that evidence.

`Backend.Apply` now returns a tagged typed result: either a simulated logical
readback or a bridge result. `internal/bridge` carries dispatch uncertainty,
local generation, receive time, observation provenance and evidence classification.
The engine consumes these separately; a field-only result always retains unknown
command causality. No physical adapter is enabled.

Tests exercise every fragment boundary, exact-deadline expiry, partial timeout,
abandon/reconnect callbacks, duplicates, coalesced/partial extras, echoes,
malformed lengths and wrong-field/value replies. A fixture explicitly demonstrates
that old wire bytes relabeled as a new ticket remain indistinguishable; the output
still cannot confirm a command. These are synthetic/sanitized offline fixtures,
not a measured physical transport or proof of a device fix.

## Typed trusted-stream implementation, 2 November 2026

`internal/bridge.Exchange` is a single-use fixture runner over a caller-supplied
deadline-aware stream. It opens no sockets/devices. The control engine now imports
its result types, with end-to-end trusted-pipe fixtures. Its internal contract version 1 is independent of HTTP schema
1.2; no public API behavior changes in this checkpoint.

`Result` separates `Dispatch` (expected/written bytes, write calls, possible
dispatch and complete transport acceptance) from an optional `Observation`
(field/value, generation/sequence, receive time and `legacy_field_match_only` or
`legacy_outer_crc_field_match_only` provenance). `Evidence` is `no_observation`
or `field_match_only`. Outcomes are only `not_dispatched` and `outcome_unknown`;
there is no legacy confirmed result. Even a mismatch is an observation with
unknown command causality. Raw errors, raw stream bytes and identity material
are not included in the result.

The fixture writes an allowlisted inner (`bridge.New`, 11 bytes) or outer-framed
(`bridge.NewOuter`, 31 bytes) setter then getter. Successful short writes
continue from the remaining slice, using the same absolute deadline. Any error,
invalid count or zero progress stops immediately. Once Write is invoked, even a
zero-byte error leaves possible dispatch true. Pre-write cancellation/expiry or
deadline setup failure is not dispatched. Accepted bytes do not prove peer
receipt. Cancellation closes the owned stream to unblock I/O; the callback is
joined before return. Every executed exchange closes its stream, including after
an observation. A second/concurrent Run is rejected before I/O and does not
close the active owner's stream.

Reads are bounded by size, call count and deadline. Fragmentation, duplicate or
partial extra bytes, echoes and malformed frames exercise the existing Session
guard. A result cannot rule out duplicates arriving in a later read; disposing
of this stream prevents local reuse but cannot flush physical MCU/vendor queues.
There is no rearm, uncertain retry, quiet-period proof or physical barrier.

Synthetic short-write fixtures and trusted `net.Pipe` tests cover partial/error
writes, deadline setup, zero progress, blocked-write/read cancellation and expiry,
fragmented observations, malformed/duplicate replies and concurrent reuse. ARM
execution evidence is recorded separately in ARM-RUNTIME.md.

On 4 November 2026, `internal/legacy/envelope.go` (`OuterGetter`, `OuterSetter`,
`WrapMailbox112`, `OuterDecoder`, `ParseOuterReadback`),
`internal/legacy.NewOuterSession` and `internal/bridge.NewOuter` added the
10-byte big-endian outer UART/LUCI envelope (`RemoteID = 0xAAAA`, `Mailbox = 112`,
`CRC-16/XMODEM` over `header[0:6] || header[8:10] || payload`) around the
allowlisted inner settings frames. Startup handshake bytes (`0xAAAA`), reset
commands and non-settings mailboxes are refused. Validated outer readbacks emit
`legacy_outer_crc_field_match_only` provenance in `bridge.Result` and remain
`outcome_unknown` and stale in `control.Engine`, because outer CRC verification
still carries no echoed transaction ID (`docs/outer-framing-validation-2026-11-04.json`).

The CRC requirement above describes the rehearsal transport. In the retained
trace of the archived MCU application, all ten mailbox-112 settings replies
carried a zero outer CRC field and would fail the strict decoder.
`speakerd -bridge-mode stock-mcu` now rehearses this direction explicitly.
Outbound setter and getter frames retain CRC-16/XMODEM. The selected inbound
profile requires kind 2, status 0, a zero CRC field, mailbox 112 and a matching
six-byte readback. The exchange reports
`legacy_outer_zero_crc_field_match_only`; public state still reports a stale
simulated field observation and `outcome_unknown`. There is no automatic
fallback between profiles. Any physical receive policy needs direction-specific
evidence from the installed MCU and Linux receive path. See the
[bench evidence receipt](v2-console-bench-validation-2026-11-05.json).

## Narrow C adapter design (not implemented)

The future Go actor owns command policy, the decoder, local generations and all
deadline/outcome decisions. C owns only an opaque board-specific handle and
bounded I/O against a version-matched verified ABI. The initial boundary should
negotiate ABI version/structure sizes and capabilities, then offer open/close,
write-remaining, read-bounded and interrupt operations. Return explicit byte
counts and typed transport errors; do not return a Boolean command-success flag.
Define monotonic time units and ARM32 integer widths explicitly. Copy input/output
buffers during each call; C must not retain Go pointers or asynchronously reuse
them. The eventual ABI requires compiled size/alignment/lifetime fixtures before
linking vendor/audio libraries. No callable C header or board mapping is claimed.

One process must own the real descriptor. A process lock alone cannot exclude
uncooperative vendor users: identify and reversibly quiesce each native owner,
prove receiver/source/volume dependencies, then acquire the device. On release,
stop callbacks, close descriptors, restore the original owner and verify actual
settings and playback paths. G1/G2 access and restore evidence precedes that
transfer. The fixture's close-per-exchange rule is a conservative test boundary,
not a proposed production UART reopen policy. A physical adapter must establish
its own safe lifetime and causal semantics.

## Engine consumption of typed results

The engine accepts exactly one simulation/bridge result branch, validates dispatch
counts/flags, contract version, local ticket agreement, field/value and receipt
times, then publishes state and command events atomically. A valid field-only
observation can update the reported value and receipt time, with provenance
`simulated_legacy_field_observation`, while remaining stale and `outcome_unknown`.
It does not count as a successful current round trip, confirm the command, change
physical health, or erase newer queued desired state. Invalid evidence retains
the previous reported value and marks the attempted field stale. A receipt older
than the current reported timestamp cannot roll state back, even when queued
commands have overlapping acceptance windows.

A valid no-dispatch result fails the command without degrading previously
observed health/state. A simulated operation cancelled before starting expires
before dispatch. Simulation observations retain the existing confirmed/mismatch
behavior. No raw bridge error strings are exposed. The default executable still
constructs only `Simulated`; trusted test adapters use in-memory pipes. Its API
continues to label all of these observations as simulated, hardware false.

## Gates before a physical adapter

Establish supported authenticated execution and G1 temporary start/stop/cleanup
with independent access; match the installed firmware/ABI and demonstrate owner
cutover/return. Verify actual service framing and sole UART ownership before
attaching the outer/inner decoders to a physical link. Capture unsolicited events
and getter/setter ordering, including short writes, late and duplicate replies
and transport reconnects.

For confirmation, demonstrate a peer-echoed nonce/sequence, a proven queue barrier,
or another version-matched causal mechanism. If none exists, expose actual values
as observations and retain `outcome_unknown` for uncertain commands. Do not promise
exactly-once physical execution. A future protocol may add a real transaction ID;
adding a local identifier to legacy JSON alone cannot do so.

Health must distinguish management, link, MCU, receiver and actual audio progress.
Per-unit identity/capabilities, freshness budgets, bounded work/backoff, explicit
recovery permissions/cooldown and before/after evidence remain physical work.
Neither this contract nor a VM/file restore passes NAND or MCU recovery gates.
