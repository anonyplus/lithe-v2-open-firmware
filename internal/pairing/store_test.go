package pairing

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func openStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(filepath.Join(t.TempDir(), "pairing.json"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestStoreRoundTripRestoresTokensButNotPIN(t *testing.T) {
	m, now := manager(t, nil)
	pin, err := m.RotatePIN()
	if err != nil {
		t.Fatal(err)
	}
	first := pair(t, m, pin, "Pixel")
	second := pair(t, m, pin, "Tablet")
	identity, err := NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	store := openStore(t)
	if err := store.Save(identity, m.Export()); err != nil {
		t.Fatal(err)
	}
	loaded, state, err := store.Load("kitchen-a1")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Fingerprint() != identity.Fingerprint() {
		t.Fatal("identity fingerprint changed across the store")
	}
	if err := loaded.Verify([][]byte{loaded.Leaf().Raw}, nil); err != nil {
		t.Fatalf("restored identity does not verify: %v", err)
	}

	restarted, err := New(Config{DeviceID: "kitchen-a1", Now: now.now})
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Restore(state); err != nil {
		t.Fatal(err)
	}
	for _, token := range []Token{first, second} {
		grant, err := restarted.Authenticate(token.Value)
		if err != nil || grant.ID != token.ID || grant.Name != token.Name {
			t.Fatalf("token did not survive restart: %+v %v", grant, err)
		}
	}
	if snapshot := restarted.Snapshot(); snapshot.Tokens != 2 || snapshot.Paired != 0 {
		t.Fatalf("unexpected restored counters: %+v", snapshot)
	}
	// The PIN is deliberately not persisted.
	if _, err := restarted.Begin(); !errors.Is(err, ErrNoPIN) {
		t.Fatalf("a PIN survived the restart: %v", err)
	}

	// A token revoked before the export stays revoked after another restore.
	restarted.Revoke(second.ID)
	again, err := New(Config{DeviceID: "kitchen-a1", Now: now.now})
	if err != nil {
		t.Fatal(err)
	}
	if err := again.Restore(restarted.Export()); err != nil {
		t.Fatal(err)
	}
	if _, err := again.Authenticate(second.Value); !errors.Is(err, ErrToken) {
		t.Fatal("revoked token was resurrected by the store")
	}
	if _, err := again.Authenticate(first.Value); err != nil {
		t.Fatal(err)
	}
}

func TestStorePersistsCooldownAndRejectedCountAcrossRestart(t *testing.T) {
	m, now := manager(t, func(c *Config) {
		c.MaxAttempts = 3
		c.Cooldown = 30 * time.Second
	})
	if _, err := m.RotatePIN(); err != nil {
		t.Fatal(err)
	}
	identity, err := NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	store := openStore(t)
	save := func(state State) error {
		return store.Save(identity, state)
	}
	if err := save(m.Export()); err != nil {
		t.Fatal(err)
	}

	challenge, err := m.Begin()
	if err != nil {
		t.Fatal(err)
	}
	clientNonce := mustNonce(t)
	wrongProof, err := Proof("00000000", m.DeviceID(), challenge.ID, challenge.ServerNonce, clientNonce)
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err := m.CompleteAndSave(challenge.ID, clientNonce, wrongProof, "Pixel", save); !errors.Is(err, ErrProof) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}

	_, state, err := store.Load("kitchen-a1")
	if err != nil {
		t.Fatal(err)
	}
	if state.Rejected != 3 || state.CooldownUntil == nil {
		t.Fatalf("expected persisted cooldown and 3 rejected proofs, got %+v", state)
	}

	restarted, err := New(Config{
		DeviceID:    "kitchen-a1",
		Now:         now.now,
		MaxAttempts: 3,
		Cooldown:    30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Restore(state); err != nil {
		t.Fatal(err)
	}
	// Rotating the PIN on startup must not clear the restored cooldown.
	newPIN, err := restarted.RotatePIN()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot := restarted.Snapshot(); snapshot.Attempts != 3 || snapshot.CooldownTill == nil {
		t.Fatalf("restored snapshot lost cooldown or attempts: %+v", snapshot)
	}
	if _, err := restarted.Begin(); !errors.Is(err, ErrCooldown) {
		t.Fatalf("expected ErrCooldown after restart, got %v", err)
	}

	now.add(31 * time.Second)
	nextChallenge, err := restarted.Begin()
	if err != nil {
		t.Fatalf("cooldown did not expire after 31s: %v", err)
	}
	complete(t, restarted, nextChallenge, newPIN, "Pixel")
}

func TestStoreSingleOwnerLockRefusesConcurrentOwner(t *testing.T) {
	store := openStore(t)
	if err := store.Lock(); err != nil {
		t.Fatalf("first lock failed: %v", err)
	}
	if err := store.Lock(); !errors.Is(err, ErrStoreLocked) || !errors.Is(err, ErrStore) {
		t.Fatalf("re-locking same Store did not return ErrStoreLocked: %v", err)
	}
	competing, err := NewStore(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := competing.Lock(); !errors.Is(err, ErrStoreLocked) || !errors.Is(err, ErrStore) {
		t.Fatalf("competing Store lock did not return ErrStoreLocked: %v", err)
	}
	if err := store.Unlock(); err != nil {
		t.Fatalf("unlock failed: %v", err)
	}
	if err := competing.Lock(); err != nil {
		t.Fatalf("competing Store could not acquire lock after release: %v", err)
	}
	if err := competing.Unlock(); err != nil {
		t.Fatalf("competing unlock failed: %v", err)
	}
}

func TestStoreSaveIsAtomicAndLeavesNoTemporaries(t *testing.T) {
	m, _ := manager(t, nil)
	pin, _ := m.RotatePIN()
	pair(t, m, pin, "Pixel")
	identity, err := NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	store := openStore(t)
	if err := store.Save(identity, m.Export()); err != nil {
		t.Fatal(err)
	}
	pair(t, m, pin, "Tablet")
	if err := store.Save(identity, m.Export()); err != nil {
		t.Fatal(err)
	}
	_, state, err := store.Load("kitchen-a1")
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Grants) != 2 {
		t.Fatalf("second save did not replace the first: %d grants", len(state.Grants))
	}
	entries, err := os.ReadDir(filepath.Dir(store.Path()))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(store.Path()) {
		t.Fatalf("temporary files left behind: %v", entries)
	}

	missing, err := NewStore(filepath.Join(t.TempDir(), "absent", "pairing.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := missing.Save(identity, m.Export()); !errors.Is(err, ErrStore) {
		t.Fatalf("save into a missing directory: %v", err)
	}
	if err := store.Save(identity, State{Version: stateVersion, DeviceID: "living-room"}); !errors.Is(err, ErrStore) {
		t.Fatalf("identity/state device mismatch accepted: %v", err)
	}
	if _, err := NewStore("   "); !errors.Is(err, ErrStore) {
		t.Fatalf("blank store path accepted: %v", err)
	}
}

func storedDocument(t *testing.T) document {
	t.Helper()
	identity, err := NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := identity.MarshalPEM()
	if err != nil {
		t.Fatal(err)
	}
	return document{
		Version:  stateVersion,
		DeviceID: "kitchen-a1",
		Identity: string(encoded),
		Issued:   1,
		Grants: []StoredGrant{{
			ID: strings.Repeat("a", 16), Name: "Pixel", Hash: strings.Repeat("0", 64),
			Expires: time.Now().UTC().Add(time.Hour), Issued: 1,
		}},
	}
}

func TestStoreRefusesMalformedDocuments(t *testing.T) {
	valid := storedDocument(t)
	encoded, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	unknown := strings.TrimSuffix(string(encoded), "}") + `,"extra":1}`
	trailing := string(encoded) + string(encoded)
	badIdentity := valid
	badIdentity.Identity = "not a pem"
	duplicate := valid
	duplicate.Grants = append(dup(valid.Grants), valid.Grants...)

	cases := map[string]string{
		"empty":         "",
		"not json":      "garbage",
		"wrong version": strings.Replace(string(encoded), `"version":1`, `"version":2`, 1),
		"unknown field": unknown,
		"trailing":      trailing,
		"bad identity":  mustJSON(t, badIdentity),
		"empty object":  "{}",
	}
	for name, body := range cases {
		store := openStore(t)
		if err := os.WriteFile(store.Path(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.Load("kitchen-a1"); !errors.Is(err, ErrStore) {
			t.Fatalf("%s: load error %v", name, err)
		}
	}

	// A duplicate grant is syntactically valid but cannot be restored.
	store := openStore(t)
	if err := os.WriteFile(store.Path(), []byte(mustJSON(t, duplicate)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, duplicatedState, err := store.Load("kitchen-a1")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := New(Config{DeviceID: "kitchen-a1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Restore(duplicatedState); !errors.Is(err, ErrState) {
		t.Fatalf("duplicate grant restored: %v", err)
	}

	// A valid document for another device is refused rather than reinterpreted.
	store = openStore(t)
	if err := os.WriteFile(store.Path(), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Load("living-room"); !errors.Is(err, ErrStore) {
		t.Fatalf("foreign device accepted: %v", err)
	}
	if _, _, err := store.Load("kitchen-a1"); err != nil {
		t.Fatalf("valid document refused: %v", err)
	}
}

func dup(grants []StoredGrant) []StoredGrant {
	return append([]StoredGrant(nil), grants...)
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestRestoreIsAllOrNothing(t *testing.T) {
	m, now := manager(t, nil)
	pin, _ := m.RotatePIN()
	existing := pair(t, m, pin, "Pixel")
	valid := m.Export()

	bad := valid
	bad.Grants = append(dup(valid.Grants), StoredGrant{ID: "zz", Name: "bad", Hash: strings.Repeat("0", 64), Issued: 2})
	if err := m.Restore(bad); !errors.Is(err, ErrState) {
		t.Fatalf("malformed state accepted: %v", err)
	}
	if _, err := m.Authenticate(existing.Value); err != nil {
		t.Fatal("a failed restore damaged the live token table")
	}

	farFuture := now.now().Add(time.Hour)
	var zeroTime time.Time
	for name, state := range map[string]State{
		"version":           {Version: 99, DeviceID: "kitchen-a1"},
		"device":            {Version: stateVersion, DeviceID: "living-room"},
		"zero issue":        {Version: stateVersion, DeviceID: "kitchen-a1", Grants: []StoredGrant{{ID: strings.Repeat("b", 16), Name: "x", Hash: strings.Repeat("0", 64), Expires: time.Now().Add(time.Hour)}}},
		"too many":          {Version: stateVersion, DeviceID: "kitchen-a1", Issued: 65, Grants: manyGrants(65)},
		"short hash":        {Version: stateVersion, DeviceID: "kitchen-a1", Issued: 1, Grants: []StoredGrant{{ID: strings.Repeat("c", 16), Name: "x", Hash: "abcd", Expires: time.Now().Add(time.Hour), Issued: 1}}},
		"negative rejected": {Version: stateVersion, DeviceID: "kitchen-a1", Rejected: -1},
		"zero cooldown":     {Version: stateVersion, DeviceID: "kitchen-a1", CooldownUntil: &zeroTime},
		"excess cooldown":   {Version: stateVersion, DeviceID: "kitchen-a1", CooldownUntil: &farFuture},
	} {
		if err := m.Restore(state); !errors.Is(err, ErrState) {
			t.Fatalf("%s: %v", name, err)
		}
	}

	// An empty, well-formed state is a legitimate "revoke every token".
	if err := m.Restore(State{Version: stateVersion, DeviceID: "kitchen-a1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Authenticate(existing.Value); !errors.Is(err, ErrToken) {
		t.Fatal("an empty restore did not clear the table")
	}
}

func manyGrants(count int) []StoredGrant {
	grants := make([]StoredGrant, count)
	for index := range grants {
		grants[index] = StoredGrant{
			ID:      strings.Repeat("0", 12) + string(rune('a'+index%26)) + "abc",
			Name:    "client",
			Hash:    strings.Repeat("0", 64),
			Expires: time.Now().Add(time.Hour),
			Issued:  uint64(index + 1),
		}
	}
	return grants
}

func TestExportDropsExpiredGrants(t *testing.T) {
	m, now := manager(t, func(c *Config) { c.TokenTTL = time.Hour })
	pin, _ := m.RotatePIN()
	old := pair(t, m, pin, "old")
	now.add(30 * time.Minute)
	fresh := pair(t, m, pin, "fresh")
	now.add(31 * time.Minute)

	state := m.Export()
	if len(state.Grants) != 1 || state.Grants[0].Name != "fresh" {
		t.Fatalf("unexpected exported grants: %+v", state.Grants)
	}
	restarted, err := New(Config{DeviceID: "kitchen-a1", Now: now.now})
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Restore(state); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Authenticate(old.Value); !errors.Is(err, ErrToken) {
		t.Fatal("expired token was restored")
	}
	if _, err := restarted.Authenticate(fresh.Value); err != nil {
		t.Fatal(err)
	}
}

func TestIdentityPEMRoundTripAndRefusals(t *testing.T) {
	identity, err := NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := identity.MarshalPEM()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "BEGIN CERTIFICATE") || !strings.Contains(string(encoded), "BEGIN PRIVATE KEY") {
		t.Fatal("PEM output is missing a block")
	}
	parsed, err := ParseIdentity("kitchen-a1", encoded)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Fingerprint() != identity.Fingerprint() {
		t.Fatal("fingerprint changed across PEM")
	}
	if _, err := ParseIdentity("living-room", encoded); !errors.Is(err, ErrDevice) {
		t.Fatalf("foreign device id accepted: %v", err)
	}

	other, err := NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	otherPEM, err := other.MarshalPEM()
	if err != nil {
		t.Fatal(err)
	}
	// Keep the certificate, take the key from another identity.
	mixed := append(block(t, encoded, certificatePEM), block(t, otherPEM, privateKeyPEM)...)
	duplicated := append(block(t, encoded, certificatePEM), block(t, encoded, certificatePEM)...)
	for name, body := range map[string][]byte{
		"empty":     nil,
		"garbage":   []byte("not pem"),
		"mixed key": mixed,
		"duplicate": duplicated,
		"trailing":  append(append([]byte{}, encoded...), []byte("trailing text")...),
		"key only":  block(t, otherPEM, privateKeyPEM),
		"cert only": block(t, encoded, certificatePEM),
	} {
		if _, err := ParseIdentity("kitchen-a1", body); !errors.Is(err, ErrKey) {
			t.Fatalf("%s: %v", name, err)
		}
	}

	// A non-P-256 key is refused even when the certificate matches it.
	private, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := *identity.Leaf()
	template.PublicKey = &private.PublicKey
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &private.PublicKey, private)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	p384 := append(pem.EncodeToMemory(&pem.Block{Type: certificatePEM, Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: privateKeyPEM, Bytes: keyDER})...)
	if _, err := ParseIdentity("kitchen-a1", p384); !errors.Is(err, ErrKey) {
		t.Fatalf("P-384 identity accepted: %v", err)
	}
}

func block(t *testing.T, encoded []byte, kind string) []byte {
	t.Helper()
	for len(encoded) > 0 {
		var parsed *pem.Block
		parsed, encoded = pem.Decode(encoded)
		if parsed == nil {
			break
		}
		if parsed.Type == kind {
			return pem.EncodeToMemory(parsed)
		}
	}
	t.Fatalf("no %s block", kind)
	return nil
}

func TestStoreFileIsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose POSIX mode bits")
	}
	identity, err := NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := manager(t, nil)
	store := openStore(t)
	if err := store.Save(identity, m.Export()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("store mode is %o, want 600", mode)
	}
	// A group-readable copy is refused even if the contents are valid.
	if err := os.Chmod(store.Path(), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Load("kitchen-a1"); !errors.Is(err, ErrStore) {
		t.Fatalf("group-readable store accepted: %v", err)
	}
}

func FuzzStoreLoad(f *testing.F) {
	f.Add([]byte("{}"))
	f.Add([]byte("not json"))
	f.Fuzz(func(t *testing.T, body []byte) {
		store, err := NewStore(filepath.Join(t.TempDir(), "pairing.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(store.Path(), body, 0o600); err != nil {
			t.Skip()
		}
		// Arbitrary bytes must never produce a usable device identity and state.
		if _, _, err := store.Load("kitchen-a1"); err == nil {
			t.Fatalf("arbitrary store accepted: %q", body)
		}
	})
}
