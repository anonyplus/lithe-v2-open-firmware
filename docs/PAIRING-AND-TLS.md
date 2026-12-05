# Control-plane pairing and TLS

Implemented 3 November 2026 in `internal/pairing`, with the served endpoint in
`internal/pairingapi` and the executable wiring in `cmd/speakerd`. This is the
replacement platform's **own** management-plane admission layer. It is not Apple
AirPlay pairing (that stays in Shairport Sync), not vendor API access, and not a
claim that any speaker currently serves this endpoint.

`speakerd -pairing` now serves it. `internal/pairing` never listens or dials;
`internal/pairingapi` terminates TLS on an explicit loopback address and nothing
else and does not print a PIN; the executable owns the flag, the store path, the
generated PIN on stderr and the optional persistence. Discovery and every real
client are still missing, and AirPlay is untouched.

## Two independent halves

### Device identity

`NewIdentity(deviceID, seed)` generates a P-256 key and a self-signed
certificate:

| Property | Value |
| --- | --- |
| Key | ECDSA P-256 |
| Subject | `CN=lithe-<device>, O=Lithe replacement platform` |
| Names | `<device>.local`, `localhost`, `127.0.0.1`, `::1` |
| Usage | `digitalSignature`, server auth only, not a CA |
| Lifetime | 365 days, backdated 5 minutes for clock skew |
| Transport | TLS 1.3 minimum, ALPN `h2` and `http/1.1` |
| Trust | trust-on-first-use on the SHA-256 fingerprint |

`ServerConfig()` returns a copy, so a caller cannot lower the minimum version or
drop the certificate on the stored identity.

There is **no** rotation, revocation list, client certificate or CA. Replacing
the key means re-pinning the fingerprint on every client; that flow does not
exist yet.

### PIN pairing

The PIN is eight digits, generated locally with rejection sampling so every
digit is uniform, and shown on the device. It is never returned by a snapshot,
never logged by this package and never stored in the repository.

```text
device                                      client
  Begin()            -> session_id, server_nonce (16 bytes each), expiry
                     <- chosen client_nonce (16 bytes)
  proof = HMAC-SHA256(PIN, "lithe-pair-v1|device|session|server_nonce|client_nonce")
  Complete(id, nonce, proof, name)
                     -> token (32 bytes) once, token id, expiry
```

Both sides call the same exported `Proof` function, so the transcript cannot
drift between the device and a client implementation. Every transcript field is
fixed-length or pattern-checked, and the separator prevents field shifting.

Token storage is deliberately one-way: the manager keeps
`SHA-256(token)` plus an id, label and expiry. A snapshot or memory dump of the
store cannot be replayed as a bearer credential.

## Bounds

| Limit | Default | Accepted range |
| --- | --- | --- |
| Challenge lifetime | 120 s | 1 s – 5 min |
| Pending challenges | 4 | 1 – 8 |
| Proof attempts per challenge | 5 | 1 – 20 |
| Cooldown after exhausted attempts | 60 s | 1 s – 10 min |
| Token lifetime | 7 days | 1 min – 30 days |
| Stored tokens | 32 | 1 – 64 |

A challenge is single-use: success and exhausted failures both remove it. Only
one `sync.Mutex`-protected map is touched, so `Begin`/`Complete`/`Authenticate`/
`Revoke` are safe to call concurrently; the race detector covers 24 concurrent
pairings against a four-session bound.

## Served endpoint

`internal/pairingapi` composes the identity, the PIN manager and the existing
foundation API into one TLS-only handler:

| Route | Admission | Purpose |
| --- | --- | --- |
| `GET /v1/pairing` | none | device id, certificate fingerprint, proof format, whether a PIN exists |
| `POST /v1/pairing/begin` | none | opens one challenge |
| `POST /v1/pairing/complete` | none | verifies the proof, returns a token exactly once |
| `GET /v1/pairing/status` | token | counters only |
| `DELETE /v1/pairing/tokens/{id}` | token | revokes one token |
| everything else | token | the existing v1 API |

`Listen` refuses anything except an explicit loopback IP, using the same check as
the rest of the prototype, and `Serve` always terminates TLS with the device
identity; there is no plaintext mode. ALPN offers `h2`, so clients may use HTTP/2,
while HTTP/1.1 still works. Bodies are capped at 2 KiB, unknown fields are
rejected and a browser `Origin` header is refused on every route.

Error mapping is fixed: 400 malformed request, 401 missing or unknown token, 403
wrong proof or browser origin, 404 unknown/used/expired challenge or token, 413
body beyond budget, 415 wrong content type, 429 cooldown or busy with a
`Retry-After` header, 503 no PIN configured. The public descriptor is the only
pre-authentication read, and it contains just the device id, certificate
fingerprint, proof format and a PIN-exists flag.

## Persistence

`Store` keeps one JSON document holding everything a device needs to restart: the
certificate, its PKCS#8 private key and the hashed token table. `Save` writes a
temporary file in the destination directory with mode 0600, flushes it, renames
it over the target and syncs the directory where the platform supports it, so a
crash cannot leave a truncated key. `Load` refuses a file above 64 KiB, unknown
fields, trailing data, a wrong version, a foreign device id, group/other-readable
mode bits (on Unix) and any identity whose certificate or key does not match the
requested device.

`Manager.Export` drops expired grants and returns the rest in issue order, along
with `rejected_proofs` and any active `cooldown_until` deadline. `Manager.Restore`
validates the whole state (including rejecting negative `rejected_proofs` or a
`cooldown_until` beyond the configured cooldown window) before replacing
anything, so one malformed grant or timestamp cannot leave a half-loaded table.
`CompleteAndSave` writes through to the store on rejected proofs as well as
token issuance, and `SetPIN`/`RotatePIN` preserve active cooldown windows so
restarting `speakerd -pairing` cannot clear an active brute-force cooldown.
`Store.Lock` acquires an exclusive single-owner kernel lock (`<store>.lock` via
`LockFileEx` on Windows and `flock` on Unix) plus an in-process owner guard, so
a second process or duplicate handle fails closed with `ErrStoreLocked` while a
hard-killed process releases its kernel lock immediately on exit. The PIN is
deliberately absent: every restart needs a fresh local PIN, while existing
clients keep their tokens. Revocation deletes the grant before an export, so a
restore cannot bring a revoked token back, and issue order plus expiry survive
because both are stored.

The store is a device secret. Never commit it, never quote it in a report and keep
it out of any shared image. Every test uses a temporary directory; no store file
exists in this repository.

## Running it

```text
speakerd -pairing -device kitchen-a1 -store /var/lib/speakerd/pairing.json \
         -listen 127.0.0.1:9443
```

`-pairing` selects the TLS endpoint instead of the development bearer token.
`-device` fixes the identifier used by both the certificate and the proof
transcript, `-store` is optional and must be an absolute path (keep it outside the
repository), and `-listen` must be an explicit loopback address. The process
prints the device URL and certificate fingerprint on stdout and either uses
`SPEAKER_PAIRING_PIN` or generates a PIN and writes it to stderr for local
display. Neither the PIN nor a token value is written to the store; only a
SHA-256 digest of each token is.

With a store attached the manager serializes issue and revocation with the file
save and publishes the new token table only after the save succeeds. Failed
saves return 500 and keep the previous grants, including a grant that would
have been evicted. A failed revocation can be retried after storage recovers.
The challenge used to issue a token is still consumed. An unreadable or invalid
existing store prevents startup.

The executed scenario hard-kills the process (no clean shutdown), restarts it on
another loopback port with the same store, and shows that the certificate
fingerprint and the issued token still work while the previous PIN does not. A
third start verifies five live tokens and rejects both revoked tokens after
concurrent issue and revocation requests.

## Threat model, stated honestly

Covered by tests:

- the endpoint accepts TLS 1.3 for its own device name, refuses another name and
  never serves application data in plaintext;
- the API is unreachable without a token and reachable with one, and a revoked or
  expired token loses access immediately;
- a proof for one session, nonce or client nonce does not work for another;
- a token is accepted only while it exists and has not expired, and is rejected
  after revocation, expiry or eviction;
- malformed proof, nonce, token and name inputs are refused before any state
  change;
- no unauthenticated input can issue a token;
- a PIN change invalidates every pending challenge;
- snapshots and grants contain no PIN, nonce or token;
- the real executable serves the endpoint, is killed without a clean shutdown,
  and after restart keeps the certificate fingerprint and the issued token while
  refusing the previous PIN.

Not covered, and not claimed:

- **Restart resets the limiter.** Cooldown and attempt counters are in memory,
  so a process restart clears them. The store keeps tokens only. Persistent rate
  limiting must live in the server or supervisor layer.
- **Approximate brute-force bound.** With the defaults, one attacker can spend
  at most `4 × 5 = 20` guesses per cooldown window, i.e. about 28,800 guesses
  per day if every window is fully used. Against an 8-digit PIN that is roughly
  ten years to exhaust the space and about five years for a 50% chance — under
  the assumption of one attacker, no restart, and the cooldown always enforced.
  Distributed sources or a restart loop invalidate that arithmetic.
- **The store is not durable against power loss by proof.** The write path is
  temp file, flush, rename and directory sync, and a hard process kill was
  tested, but no power-cut or filesystem-reordering test was run and the target
  filesystem is untested.
- **One process owns the store.** There is no lock or lease, so two speakers
  sharing a store, or two processes on one device, would corrupt each other's
  view. In-process issue and revocation are serialized by the manager mutex.
- **The limiter is per challenge.** An attacker who stays below the attempt
  budget and abandons a challenge is only slowed by the 120-second challenge
  lifetime and the four-pending-session bound, not by the cooldown. The
  documented daily guess rate assumes every challenge is driven to its budget.
- **No DoS resistance.** Bounds stop unbounded memory growth, not CPU or socket
  exhaustion; the listener has fixed header/body timeouts and a 2 KiB body cap
  but no connection limiter.
- **No client identity.** Tokens are bearer credentials. Anyone who obtains one
  is that client until it is revoked.
- **No timing-hardening claim.** Proofs use `hmac.Equal` and tokens use
  `crypto/subtle`; no statistical timing measurement was performed.

## What is still missing before this is real

1. A real PIN display path on the device (web UI, LED sequence or local console)
   and a way to rotate the PIN without restarting the process or touching a
   browser session.
2. An OS-level or supervisor-level limiter that survives restart; the file store
   keeps tokens but not cooldown or attempt counters.
3. Client implementations: HA, Android and a CLI, all pinning the fingerprint.
4. Discovery advertisement so a client learns the device name and fingerprint
   without guessing an address, plus a LAN binding that is a deliberate decision
   rather than the current loopback-only refusal.
5. An owner decision on per-person tokens versus a shared household PIN; the
   current code supports per-device tokens but does not decide the policy.
6. Key rotation and lost-store recovery: today a lost store means a new identity
   and every client must re-pin and re-pair.

## Evidence

Local, this host, 3 November 2026: 11 library behaviour tests plus one fuzz
target, 9 endpoint tests over a real loopback TLS 1.3 listener, and 7
store/identity tests (one Unix-only) plus a second fuzz target. Race, vet,
Windows and ARM builds pass, and the recorded fuzz runs completed without a
failure. On 4 November, the wiring scenario verified three real service starts,
including overlapping token mutations. An endpoint regression exercises a failed
issue at token capacity and a failed revocation, then retries after restoring the
store directory. Exact
hashes and limits:
[pairing-validation-2026-11-03.json](pairing-validation-2026-11-03.json),
[pairing-endpoint-validation-2026-11-03.json](pairing-endpoint-validation-2026-11-03.json),
[pairing-store-validation-2026-11-03.json](pairing-store-validation-2026-11-03.json)
and [pairing-wiring-validation-2026-11-03.json](pairing-wiring-validation-2026-11-03.json).

No speaker, audio device or vendor interface was contacted. The endpoint test
client connects only to `127.0.0.1`, the listener is closed before each test ends,
and every store test writes inside a temporary directory that is removed
afterwards. The wiring run writes its store to a temporary directory outside the
repository, never prints the PIN or token, and deletes both the token file and
the store directory when it finishes.
