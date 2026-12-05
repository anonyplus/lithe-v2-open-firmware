package bluetooth

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Bluetooth HCI Event codes & Link Control OGF=0x01 opcodes for SSP Just-Works pairing.
const (
	hciPacketEvent = 0x04

	evtPinCodeRequest          = 0x16
	evtLinkKeyRequest          = 0x17
	evtLinkKeyNotification     = 0x18
	evtIOCapabilityRequest     = 0x31
	evtUserConfirmationRequest = 0x33

	opcodeLinkKeyRequestReply        = 0x040B // OGF=0x01 OCF=0x000B
	opcodeLinkKeyRequestNegReply     = 0x040C // OGF=0x01 OCF=0x000C
	opcodePinCodeRequestReply        = 0x040D // OGF=0x01 OCF=0x000D
	opcodePinCodeRequestNegReply     = 0x040E // OGF=0x01 OCF=0x000E
	opcodeIOCapabilityReply          = 0x042B // OGF=0x01 OCF=0x002B
	opcodeUserConfirmationReply      = 0x042C // OGF=0x01 OCF=0x002C
	opcodeUserConfirmationNegReply   = 0x042D // OGF=0x01 OCF=0x002D
	opcodeIOCapabilityNegReply       = 0x0434 // OGF=0x01 OCF=0x0034
)

// PairingPolicy controls whether unbonded peers may pair and whether legacy static PIN mode is active.
type PairingPolicy struct {
	AllowNewPairing bool
	PinEnabled      bool
	Pin             string
}

// StoredLinkKey holds a persisted BR/EDR link key with MGMT metadata.
type StoredLinkKey struct {
	Addr    [6]byte
	Key     [16]byte
	KeyType byte
	PinLen  byte
}

type linkKeyMeta struct {
	KeyType byte   `json:"key_type"`
	PinLen  byte   `json:"pin_len"`
	Name    string `json:"name,omitempty"`
}

// LinkKeyStore persists paired Bluetooth peer 16-byte link keys across reboots.
type LinkKeyStore struct {
	mu   sync.Mutex
	path string
	keys map[string]string      // uppercase "AA:BB:CC:DD:EE:FF" -> 32-char hex key
	meta map[string]linkKeyMeta // optional metadata keyed by formatted BD_ADDR
}

// NewLinkKeyStore loads existing Bluetooth link keys from path (missing file is treated as empty).
func NewLinkKeyStore(path string) *LinkKeyStore {
	s := &LinkKeyStore{
		path: path,
		keys: make(map[string]string),
		meta: make(map[string]linkKeyMeta),
	}
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(data, &s.keys)
		}
		if data, err := os.ReadFile(path + ".meta"); err == nil {
			_ = json.Unmarshal(data, &s.meta)
		}
	}
	return s
}

func formatBDAddr(addr [6]byte) string {
	return fmt.Sprintf("%02X:%02X:%02X:%02X:%02X:%02X",
		addr[5], addr[4], addr[3], addr[2], addr[1], addr[0])
}

func parseBDAddr(s string) ([6]byte, bool) {
	var out [6]byte
	if len(s) != 17 {
		return out, false
	}
	clean := make([]byte, 0, 12)
	for i := 0; i < len(s); i++ {
		if i%3 == 2 {
			if s[i] != ':' {
				return out, false
			}
			continue
		}
		clean = append(clean, s[i])
	}
	raw, err := hex.DecodeString(string(clean))
	if err != nil || len(raw) != 6 {
		return out, false
	}
	for i := 0; i < 6; i++ {
		out[i] = raw[5-i]
	}
	return out, true
}

// Get returns the saved 16-byte link key for addr if paired.
func (s *LinkKeyStore) Get(addr [6]byte) ([16]byte, bool) {
	var out [16]byte
	s.mu.Lock()
	hexKey, ok := s.keys[formatBDAddr(addr)]
	s.mu.Unlock()
	if !ok {
		return out, false
	}
	raw, err := hex.DecodeString(hexKey)
	if err != nil || len(raw) != 16 {
		return out, false
	}
	copy(out[:], raw)
	return out, true
}

// Put saves a peer's 16-byte link key atomically to disk.
func (s *LinkKeyStore) Put(addr [6]byte, key [16]byte) error {
	return s.PutWithMeta(addr, key, 0x04, 0)
}

// PutWithMeta saves a peer's 16-byte link key and MGMT key type/pin length atomically to disk.
func (s *LinkKeyStore) PutWithMeta(addr [6]byte, key [16]byte, keyType, pinLen byte) error {
	id := formatBDAddr(addr)
	s.mu.Lock()
	prev := s.meta[id]
	s.keys[id] = hex.EncodeToString(key[:])
	s.meta[id] = linkKeyMeta{KeyType: keyType, PinLen: pinLen, Name: prev.Name}
	data, err := json.MarshalIndent(s.keys, "", "  ")
	metaData, metaErr := json.MarshalIndent(s.meta, "", "  ")
	path := s.path
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return writeLinkKeyFiles(path, data, metaData, metaErr)
}

// GetName returns the last recorded Bluetooth friendly name for addr, if any.
func (s *LinkKeyStore) GetName(addr [6]byte) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	name := s.meta[formatBDAddr(addr)].Name
	s.mu.Unlock()
	return name
}

// SetName persists a friendly name for addr if non-empty and changed.
func (s *LinkKeyStore) SetName(addr [6]byte, name string) error {
	if s == nil || name == "" {
		return nil
	}
	id := formatBDAddr(addr)
	s.mu.Lock()
	meta := s.meta[id]
	if meta.Name == name {
		s.mu.Unlock()
		return nil
	}
	meta.Name = name
	s.meta[id] = meta
	data, err := json.MarshalIndent(s.keys, "", "  ")
	metaData, metaErr := json.MarshalIndent(s.meta, "", "  ")
	path := s.path
	s.mu.Unlock()
	if path == "" || err != nil {
		return err
	}
	return writeLinkKeyFiles(path, data, metaData, metaErr)
}

// Delete removes any persisted link key and metadata for addr atomically.
func (s *LinkKeyStore) Delete(addr [6]byte) error {
	id := formatBDAddr(addr)
	s.mu.Lock()
	_, hasKey := s.keys[id]
	_, hasMeta := s.meta[id]
	if !hasKey && !hasMeta {
		s.mu.Unlock()
		return nil
	}
	delete(s.keys, id)
	delete(s.meta, id)
	data, err := json.MarshalIndent(s.keys, "", "  ")
	metaData, metaErr := json.MarshalIndent(s.meta, "", "  ")
	path := s.path
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return writeLinkKeyFiles(path, data, metaData, metaErr)
}

func writeLinkKeyFiles(path string, data, metaData []byte, metaErr error) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if metaErr == nil {
		metaTmp := path + ".meta.tmp"
		if err := os.WriteFile(metaTmp, metaData, 0600); err == nil {
			_ = os.Rename(metaTmp, path+".meta")
		}
	}
	return nil
}

// Entries returns all persisted link keys converted into MGMT load_link_keys wire format.
func (s *LinkKeyStore) Entries() []StoredLinkKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]StoredLinkKey, 0, len(s.keys))
	for addrStr, hexKey := range s.keys {
		addr, ok := parseBDAddr(addrStr)
		if !ok {
			continue
		}
		rawKey, err := hex.DecodeString(hexKey)
		if err != nil || len(rawKey) != 16 {
			continue
		}
		meta, hasMeta := s.meta[addrStr]
		keyType := meta.KeyType
		if !hasMeta {
			keyType = 0x04 // Unauthenticated Combination Key generated from P-192
		}
		var keyArr [16]byte
		copy(keyArr[:], rawKey)
		out = append(out, StoredLinkKey{
			Addr:    addr,
			Key:     keyArr,
			KeyType: keyType,
			PinLen:  meta.PinLen,
		})
	}
	return out
}

// BuildIOCapabilityReply replies NoInputNoOutput (Just-Works) + General Bonding.
func BuildIOCapabilityReply(addr [6]byte) []byte {
	params := make([]byte, 9)
	copy(params[0:6], addr[:])
	params[6] = 0x03 // NoInputNoOutput
	params[7] = 0x00 // OOB data not present
	params[8] = 0x04 // General Bonding, no MITM required
	return buildHCICommand(opcodeIOCapabilityReply, params)
}

// BuildIOCapabilityNegReply rejects pairing when new-device pairing mode is disabled.
func BuildIOCapabilityNegReply(addr [6]byte, reason byte) []byte {
	var params [7]byte
	copy(params[0:6], addr[:])
	params[6] = reason
	return buildHCICommand(opcodeIOCapabilityNegReply, params[:])
}

// BuildUserConfirmationReply accepts a Simple Secure Pairing numeric comparison.
func BuildUserConfirmationReply(addr [6]byte) []byte {
	return buildHCICommand(opcodeUserConfirmationReply, addr[:])
}

// BuildUserConfirmationNegReply rejects a Simple Secure Pairing numeric comparison.
func BuildUserConfirmationNegReply(addr [6]byte) []byte {
	return buildHCICommand(opcodeUserConfirmationNegReply, addr[:])
}

// BuildLinkKeyReply supplies a stored 16-byte link key for a returning paired peer.
func BuildLinkKeyReply(addr [6]byte, key [16]byte) []byte {
	params := make([]byte, 22)
	copy(params[0:6], addr[:])
	copy(params[6:22], key[:])
	return buildHCICommand(opcodeLinkKeyRequestReply, params)
}

// BuildLinkKeyNegReply tells the controller no link key is stored so fresh SSP pairing proceeds.
func BuildLinkKeyNegReply(addr [6]byte) []byte {
	return buildHCICommand(opcodeLinkKeyRequestNegReply, addr[:])
}

// BuildPinCodeReply replies with a legacy PIN (e.g. "0000" or custom PIN) for legacy pairing.
func BuildPinCodeReply(addr [6]byte, pin string) []byte {
	if len(pin) > 16 {
		pin = pin[:16]
	}
	params := make([]byte, 23)
	copy(params[0:6], addr[:])
	params[6] = byte(len(pin))
	copy(params[7:7+len(pin)], pin)
	return buildHCICommand(opcodePinCodeRequestReply, params)
}

// BuildPinCodeNegReply rejects legacy PIN pairing when pairing mode is disabled.
func BuildPinCodeNegReply(addr [6]byte) []byte {
	return buildHCICommand(opcodePinCodeRequestNegReply, addr[:])
}

// HandlePairingEvent inspects a raw HCI event packet (with leading 0x04 packet type byte)
// and returns the HCI command packet to send in response, if any.
func HandlePairingEvent(pkt []byte, store *LinkKeyStore) []byte {
	return HandlePairingEventWithPolicy(pkt, store, PairingPolicy{AllowNewPairing: true})
}

// HandlePairingEventWithPolicy inspects a raw HCI pairing/auth event and returns the
// appropriate HCI reply respecting pairing mode and optional static PIN policy.
func HandlePairingEventWithPolicy(pkt []byte, store *LinkKeyStore, policy PairingPolicy) []byte {
	if len(pkt) < 3 || pkt[0] != hciPacketEvent {
		return nil
	}
	evtCode := pkt[1]
	params := pkt[3:]
	switch evtCode {
	case evtPinCodeRequest:
		if len(params) < 6 {
			return nil
		}
		var addr [6]byte
		copy(addr[:], params[:6])
		if !policy.AllowNewPairing {
			fmt.Fprintf(os.Stderr, "bt hci: PinCodeRequest from %s -> rejected (pairing mode off)\n", formatBDAddr(addr))
			return BuildPinCodeNegReply(addr)
		}
		pin := "0000"
		if policy.PinEnabled && policy.Pin != "" {
			pin = policy.Pin
			fmt.Fprintf(os.Stderr, "bt hci: PinCodeRequest from %s -> replying configured PIN (len=%d)\n", formatBDAddr(addr), len(pin))
		} else {
			fmt.Fprintf(os.Stderr, "bt hci: PinCodeRequest from %s -> replying default legacy PIN\n", formatBDAddr(addr))
		}
		return BuildPinCodeReply(addr, pin)

	case evtIOCapabilityRequest:
		if len(params) < 6 {
			return nil
		}
		var addr [6]byte
		copy(addr[:], params[:6])
		if !policy.AllowNewPairing {
			fmt.Fprintf(os.Stderr, "bt hci: IOCapabilityRequest from %s -> rejected (pairing mode off)\n", formatBDAddr(addr))
			return BuildIOCapabilityNegReply(addr, 0x18)
		}
		fmt.Fprintf(os.Stderr, "bt hci: IOCapabilityRequest from %s -> NoInputNoOutput\n", formatBDAddr(addr))
		return BuildIOCapabilityReply(addr)

	case evtUserConfirmationRequest:
		if len(params) < 6 {
			return nil
		}
		var addr [6]byte
		copy(addr[:], params[:6])
		if !policy.AllowNewPairing {
			fmt.Fprintf(os.Stderr, "bt hci: UserConfirmationRequest from %s -> rejected (pairing mode off)\n", formatBDAddr(addr))
			return BuildUserConfirmationNegReply(addr)
		}
		fmt.Fprintf(os.Stderr, "bt hci: UserConfirmationRequest from %s -> accept\n", formatBDAddr(addr))
		return BuildUserConfirmationReply(addr)

	case evtLinkKeyRequest:
		if len(params) < 6 {
			return nil
		}
		var addr [6]byte
		copy(addr[:], params[:6])
		if store != nil {
			if key, ok := store.Get(addr); ok {
				fmt.Fprintf(os.Stderr, "bt hci: LinkKeyRequest from %s -> found stored key\n", formatBDAddr(addr))
				return BuildLinkKeyReply(addr, key)
			}
		}
		fmt.Fprintf(os.Stderr, "bt hci: LinkKeyRequest from %s -> negative reply (fresh pairing)\n", formatBDAddr(addr))
		return BuildLinkKeyNegReply(addr)

	case evtLinkKeyNotification:
		if len(params) < 22 || store == nil {
			return nil
		}
		var addr [6]byte
		var key [16]byte
		copy(addr[:], params[0:6])
		copy(key[:], params[6:22])
		_, alreadyKnown := store.Get(addr)
		if !policy.AllowNewPairing && !alreadyKnown {
			fmt.Fprintf(os.Stderr, "bt hci: LinkKeyNotification from %s ignored (pairing mode off)\n", formatBDAddr(addr))
			return nil
		}
		keyType := byte(0x04)
		if len(params) >= 23 {
			keyType = params[22]
		}
		var pinLen byte
		if policy.PinEnabled && policy.Pin != "" && keyType == 0x00 {
			pinLen = byte(len(policy.Pin))
		}
		fmt.Fprintf(os.Stderr, "bt hci: LinkKeyNotification from %s key_type=%d -> saved\n", formatBDAddr(addr), keyType)
		_ = store.PutWithMeta(addr, key, keyType, pinLen)
		return nil
	}
	return nil
}
