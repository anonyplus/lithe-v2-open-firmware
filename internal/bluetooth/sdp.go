package bluetooth

import (
	"bytes"
	"encoding/binary"
)

// Bluetooth SDP PDU IDs (Core Spec Vol 3 Part B).
const (
	sdpErrorResponse                 = 0x01
	sdpServiceSearchRequest          = 0x02
	sdpServiceSearchResponse         = 0x03
	sdpServiceAttributeRequest       = 0x04
	sdpServiceAttributeResponse      = 0x05
	sdpServiceSearchAttributeRequest = 0x06
	sdpServiceSearchAttributeResp    = 0x07

	a2dpSinkRecordHandle        uint32 = 0x00010001
	avrcpTargetRecordHandle     uint32 = 0x00010002
	avrcpControllerRecordHandle uint32 = 0x00010003
	pnpInfoRecordHandle         uint32 = 0x00010004
)

type sdpServiceRecord struct {
	handle uint32
	uuids  map[uint32]bool
	data   []byte
}

func sdpU16(v uint16) []byte   { return []byte{0x09, byte(v >> 8), byte(v)} }
func sdpU32(v uint32) []byte   { return []byte{0x0A, byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)} }
func sdpUUID16(v uint16) []byte { return []byte{0x19, byte(v >> 8), byte(v)} }
func sdpBool(v bool) []byte {
	if v {
		return []byte{0x28, 0x01}
	}
	return []byte{0x28, 0x00}
}
func sdpString(s string) []byte {
	if len(s) > 255 {
		s = s[:255]
	}
	return append([]byte{0x25, byte(len(s))}, s...)
}
func sdpAttr(id uint16, val []byte) []byte {
	return append(sdpU16(id), val...)
}

// BuildA2DPSinkServiceRecord constructs a spec-compliant SDP Data Element Sequence
// advertising an A2DP 1.3 Audio Sink (UUID 0x110B) over L2CAP PSM 0x0019 (AVDTP 1.3).
func BuildA2DPSinkServiceRecord() []byte {
	return sdpSequence(
		sdpAttr(0x0000, sdpU32(a2dpSinkRecordHandle)),
		sdpAttr(0x0001, sdpSequence(sdpUUID16(0x110B))),
		sdpAttr(0x0004, sdpSequence(
			sdpSequence(sdpUUID16(0x0100), sdpU16(0x0019)),
			sdpSequence(sdpUUID16(0x0019), sdpU16(0x0103)),
		)),
		sdpAttr(0x0005, sdpSequence(sdpUUID16(0x1002))),
		sdpAttr(0x0006, sdpSequence(sdpU16(0x656E), sdpU16(0x006A), sdpU16(0x0100))),
		sdpAttr(0x0009, sdpSequence(
			sdpSequence(sdpUUID16(0x110D), sdpU16(0x0103)),
		)),
		sdpAttr(0x0100, sdpString("Advanced Audio Sink")),
		sdpAttr(0x0311, sdpU16(0x0002)), // Amplifier
	)
}

func buildAVRCPTargetServiceRecord() []byte {
	return sdpSequence(
		sdpAttr(0x0000, sdpU32(avrcpTargetRecordHandle)),
		sdpAttr(0x0001, sdpSequence(sdpUUID16(0x110C))),
		sdpAttr(0x0004, sdpSequence(
			sdpSequence(sdpUUID16(0x0100), sdpU16(0x0017)),
			sdpSequence(sdpUUID16(0x0017), sdpU16(0x0104)),
		)),
		sdpAttr(0x0005, sdpSequence(sdpUUID16(0x1002))),
		sdpAttr(0x0009, sdpSequence(
			sdpSequence(sdpUUID16(0x110E), sdpU16(0x0104)),
		)),
		sdpAttr(0x0311, sdpU16(0x0002)), // Category 2 Amplifier / Absolute Volume
	)
}

func buildAVRCPControllerServiceRecord() []byte {
	return sdpSequence(
		sdpAttr(0x0000, sdpU32(avrcpControllerRecordHandle)),
		sdpAttr(0x0001, sdpSequence(sdpUUID16(0x110E), sdpUUID16(0x110F))),
		sdpAttr(0x0004, sdpSequence(
			sdpSequence(sdpUUID16(0x0100), sdpU16(0x0017)),
			sdpSequence(sdpUUID16(0x0017), sdpU16(0x0104)),
		)),
		sdpAttr(0x0005, sdpSequence(sdpUUID16(0x1002))),
		sdpAttr(0x0009, sdpSequence(
			sdpSequence(sdpUUID16(0x110E), sdpU16(0x0106)),
		)),
		sdpAttr(0x0311, sdpU16(0x0001)),
	)
}

func buildPnPInfoServiceRecord() []byte {
	return sdpSequence(
		sdpAttr(0x0000, sdpU32(pnpInfoRecordHandle)),
		sdpAttr(0x0001, sdpSequence(sdpUUID16(0x1200))),
		sdpAttr(0x0005, sdpSequence(sdpUUID16(0x1002))),
		sdpAttr(0x0200, sdpU16(0x0103)), // SpecificationID 1.3
		sdpAttr(0x0201, sdpU16(0x000F)), // VendorID
		sdpAttr(0x0202, sdpU16(0x1200)), // ProductID
		sdpAttr(0x0203, sdpU16(0x0100)), // Version
		sdpAttr(0x0204, sdpBool(true)),  // PrimaryRecord
		sdpAttr(0x0205, sdpU16(0x0001)), // VendorIDSource (Bluetooth SIG)
	)
}

func uuidSet(ids ...uint32) map[uint32]bool {
	m := make(map[uint32]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func sdpServiceRecords() []sdpServiceRecord {
	return []sdpServiceRecord{
		{
			handle: a2dpSinkRecordHandle,
			uuids:  uuidSet(0x0019, 0x0100, 0x1002, 0x110B, 0x110D),
			data:   BuildA2DPSinkServiceRecord(),
		},
		{
			handle: avrcpTargetRecordHandle,
			uuids:  uuidSet(0x0017, 0x0100, 0x1002, 0x110C, 0x110E),
			data:   buildAVRCPTargetServiceRecord(),
		},
		{
			handle: avrcpControllerRecordHandle,
			uuids:  uuidSet(0x0017, 0x0100, 0x1002, 0x110E, 0x110F),
			data:   buildAVRCPControllerServiceRecord(),
		},
		{
			handle: pnpInfoRecordHandle,
			uuids:  uuidSet(0x0100, 0x1002, 0x1200),
			data:   buildPnPInfoServiceRecord(),
		},
	}
}

func sdpSequence(items ...[]byte) []byte {
	var body []byte
	for _, item := range items {
		body = append(body, item...)
	}
	if len(body) < 256 {
		return append([]byte{0x35, byte(len(body))}, body...)
	}
	return append([]byte{0x36, byte(len(body) >> 8), byte(len(body))}, body...)
}

// sdpElement reads the elements used by the service record and query lists.
func sdpElement(data []byte) (tag byte, value, rest []byte, ok bool) {
	if len(data) == 0 {
		return 0, nil, nil, false
	}
	header, size := 1, 0
	switch data[0] {
	case 0x08, 0x28:
		size = 1
	case 0x09, 0x19:
		size = 2
	case 0x0a, 0x1a:
		size = 4
	case 0x1c:
		size = 16
	case 0x25, 0x35:
		if len(data) < 2 {
			return 0, nil, nil, false
		}
		header, size = 2, int(data[1])
	case 0x26, 0x36:
		if len(data) < 3 {
			return 0, nil, nil, false
		}
		header, size = 3, int(binary.BigEndian.Uint16(data[1:3]))
	default:
		return 0, nil, nil, false
	}
	if header+size > len(data) {
		return 0, nil, nil, false
	}
	return data[0], data[header : header+size], data[header+size:], true
}

func sdpQuerySequence(data []byte) (value, rest []byte, ok bool) {
	tag, value, rest, ok := sdpElement(data)
	return value, rest, ok && (tag == 0x35 || tag == 0x36)
}

func sdpMatchingRecords(pattern []byte) ([]sdpServiceRecord, bool) {
	if len(pattern) == 0 {
		return nil, false
	}
	btSuffix := []byte{0, 0, 0x10, 0, 0x80, 0, 0, 0x80, 0x5f, 0x9b, 0x34, 0xfb}
	var want []uint32
	nonBT := false
	for len(pattern) > 0 {
		tag, value, rest, ok := sdpElement(pattern)
		if !ok {
			return nil, false
		}
		pattern = rest
		var uuid uint32
		switch tag {
		case 0x19:
			uuid = uint32(binary.BigEndian.Uint16(value))
		case 0x1a:
			uuid = binary.BigEndian.Uint32(value)
		case 0x1c:
			if !bytes.Equal(value[4:], btSuffix) {
				nonBT = true
				continue
			}
			uuid = binary.BigEndian.Uint32(value[:4])
		default:
			return nil, false
		}
		want = append(want, uuid)
	}
	if nonBT {
		return nil, true
	}
	var matched []sdpServiceRecord
	for _, rec := range sdpServiceRecords() {
		ok := true
		for _, u := range want {
			if !rec.uuids[u] {
				ok = false
				break
			}
		}
		if ok {
			matched = append(matched, rec)
		}
	}
	return matched, true
}

type sdpAttrRange struct{ first, last uint16 }

func sdpAttributeRanges(list []byte) ([]sdpAttrRange, bool) {
	if len(list) == 0 {
		return nil, false
	}
	var ranges []sdpAttrRange
	for len(list) > 0 {
		tag, value, rest, ok := sdpElement(list)
		if !ok || (tag != 0x09 && tag != 0x0a) {
			return nil, false
		}
		first := binary.BigEndian.Uint16(value)
		last := first
		if tag == 0x0a {
			last = binary.BigEndian.Uint16(value[2:])
		}
		if last < first {
			return nil, false
		}
		ranges = append(ranges, sdpAttrRange{first, last})
		list = rest
	}
	return ranges, true
}

func sdpFilteredRecord(rawRecord []byte, ranges []sdpAttrRange) []byte {
	record, _, _ := sdpQuerySequence(rawRecord)
	var attrs [][]byte
	for len(record) > 0 {
		_, idData, value, _ := sdpElement(record)
		_, _, rest, _ := sdpElement(value)
		id := binary.BigEndian.Uint16(idData)
		for _, r := range ranges {
			if r.first <= id && id <= r.last {
				attrs = append(attrs, record[:len(record)-len(rest)])
				break
			}
		}
		record = rest
	}
	return sdpSequence(attrs...)
}

func sdpAttributeFragment(data, continuation []byte, maximum int) ([]byte, bool) {
	offset := 0
	switch {
	case len(continuation) == 1 && continuation[0] == 0:
	case len(continuation) == 3 && continuation[0] == 2:
		offset = int(binary.BigEndian.Uint16(continuation[1:]))
		if offset == 0 || offset >= len(data) {
			return nil, false
		}
	default:
		return nil, false
	}
	end := min(len(data), offset+maximum)
	params := binary.BigEndian.AppendUint16(nil, uint16(end-offset))
	params = append(params, data[offset:end]...)
	if end == len(data) {
		return append(params, 0), true
	}
	return binary.BigEndian.AppendUint16(append(params, 2), uint16(end)), true
}

// HandleSDPPDU processes an incoming SDP request PDU on L2CAP PSM 0x0001.
func HandleSDPPDU(req []byte) []byte {
	if len(req) < 5 {
		return nil
	}
	buildResp := func(respID byte, params []byte) []byte {
		out := []byte{respID, req[1], req[2]}
		out = binary.BigEndian.AppendUint16(out, uint16(len(params)))
		return append(out, params...)
	}
	failure := func(code byte) []byte {
		return buildResp(sdpErrorResponse, []byte{0, code})
	}
	data := req[5:]
	if int(binary.BigEndian.Uint16(req[3:5])) != len(data) {
		return failure(4) // Invalid PDU size.
	}

	var matched []sdpServiceRecord
	switch req[0] {
	case sdpServiceSearchRequest, sdpServiceSearchAttributeRequest:
		pattern, rest, ok := sdpQuerySequence(data)
		if !ok {
			return failure(3)
		}
		matched, ok = sdpMatchingRecords(pattern)
		if !ok {
			return failure(3)
		}
		data = rest
	case sdpServiceAttributeRequest:
		if len(data) < 4 {
			return failure(3)
		}
		wantHandle := binary.BigEndian.Uint32(data[:4])
		for _, rec := range sdpServiceRecords() {
			if rec.handle == wantHandle {
				matched = []sdpServiceRecord{rec}
				break
			}
		}
		if len(matched) == 0 {
			return failure(2) // Invalid service record handle.
		}
		data = data[4:]
	default:
		return failure(3)
	}

	if len(data) < 3 {
		return failure(3)
	}
	maximum := int(binary.BigEndian.Uint16(data[:2]))
	data = data[2:]
	if req[0] == sdpServiceSearchRequest {
		if maximum == 0 {
			return failure(3)
		}
		if len(data) != 1 || data[0] != 0 {
			return failure(5) // Invalid continuation state.
		}
		if len(matched) == 0 {
			return buildResp(sdpServiceSearchResponse, make([]byte, 5))
		}
		count := min(maximum, len(matched))
		params := binary.BigEndian.AppendUint16(nil, uint16(len(matched)))
		params = binary.BigEndian.AppendUint16(params, uint16(count))
		for i := 0; i < count; i++ {
			params = binary.BigEndian.AppendUint32(params, matched[i].handle)
		}
		return buildResp(sdpServiceSearchResponse, append(params, 0))
	}

	if maximum < 7 {
		return failure(3)
	}
	list, continuation, ok := sdpQuerySequence(data)
	if !ok {
		return failure(3)
	}
	ranges, ok := sdpAttributeRanges(list)
	if !ok {
		return failure(3)
	}
	responseID := byte(sdpServiceAttributeResponse)
	var payload []byte
	if req[0] == sdpServiceSearchAttributeRequest {
		responseID = sdpServiceSearchAttributeResp
		var nonEmpty [][]byte
		for _, rec := range matched {
			filtered := sdpFilteredRecord(rec.data, ranges)
			if len(filtered) > 2 {
				nonEmpty = append(nonEmpty, filtered)
			}
		}
		payload = sdpSequence(nonEmpty...)
	} else {
		payload = sdpFilteredRecord(matched[0].data, ranges)
	}
	params, ok := sdpAttributeFragment(payload, continuation, maximum)
	if !ok {
		return failure(5)
	}
	return buildResp(responseID, params)
}
