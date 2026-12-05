package bluetooth

import "encoding/binary"

const (
	hciPacketCommand = 0x01
	hciPacketACL     = 0x02

	// Standard Bluetooth HCI OGF/OCF opcodes (little-endian on wire).
	opcodeDisconnect                    = 0x0406 // OGF=0x01 OCF=0x0006
	opcodeAcceptConnectionRequest       = 0x0409 // OGF=0x01 OCF=0x0009
	opcodeRejectConnectionRequest       = 0x040A // OGF=0x01 OCF=0x000A
	opcodeChangeConnectionPacketType    = 0x040F // OGF=0x01 OCF=0x000F
	opcodeRemoteNameRequest             = 0x0419 // OGF=0x01 OCF=0x0019
	opcodeReadRemoteSupportedFeatures   = 0x041B // OGF=0x01 OCF=0x001B
	opcodeReadRemoteExtendedFeatures    = 0x041C // OGF=0x01 OCF=0x001C
	opcodeWriteLinkPolicy               = 0x080D // OGF=0x02 OCF=0x000D
	opcodeWriteDefaultLinkPolicy        = 0x080F // OGF=0x02 OCF=0x000F
	opcodeSetEventMask                  = 0x0C01 // OGF=0x03 OCF=0x0001
	opcodeReset                         = 0x0C03 // OGF=0x03 OCF=0x0003
	opcodeWriteLocalName                = 0x0C13 // OGF=0x03 OCF=0x0013
	opcodeWritePageTimeout              = 0x0C18 // OGF=0x03 OCF=0x0018
	opcodeWriteScanEnable               = 0x0C1A // OGF=0x03 OCF=0x001A
	opcodeWriteInquiryScanActivity      = 0x0C1E // OGF=0x03 OCF=0x001E
	opcodeWriteClassOfDev               = 0x0C24 // OGF=0x03 OCF=0x0024
	opcodeHostBufferSize                = 0x0C33 // OGF=0x03 OCF=0x0033
	opcodeWriteCurrentIACLAP            = 0x0C3A // OGF=0x03 OCF=0x003A
	opcodeWriteInquiryScanType          = 0x0C43 // OGF=0x03 OCF=0x0043
	opcodeWritePageScanType             = 0x0C47 // OGF=0x03 OCF=0x0047
	opcodeWriteEIR                      = 0x0C52 // OGF=0x03 OCF=0x0052
	opcodeWriteSimplePair               = 0x0C56 // OGF=0x03 OCF=0x0056
	opcodeWriteLEHostSupport            = 0x0C6D // OGF=0x03 OCF=0x006D
	opcodeWriteSecureConnHostSupport    = 0x0C7A // OGF=0x03 OCF=0x007A
	opcodeReadBufferSize                = 0x1005 // OGF=0x04 OCF=0x0005
	opcodeReadBDAddr                    = 0x1009 // OGF=0x04 OCF=0x0009

	// Audio (0x200000) | Rendering (0x040000) | Major Audio/Video (0x000400) | Minor Loudspeaker (0x000014).
	ClassOfDeviceLoudspeaker uint32 = 0x240414
)

var defaultUserEventMask = [8]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xBF, 0x3D}

func buildHCICommand(opcode uint16, params []byte) []byte {
	pkt := make([]byte, 4+len(params))
	pkt[0] = hciPacketCommand
	binary.LittleEndian.PutUint16(pkt[1:3], opcode)
	pkt[3] = byte(len(params))
	copy(pkt[4:], params)
	return pkt
}

// BuildHCIReset builds an HCI_Reset command packet.
func BuildHCIReset() []byte {
	return buildHCICommand(opcodeReset, nil)
}

// BuildWriteLocalName builds an HCI_Write_Local_Name command packet (248-byte NUL-padded UTF-8 name).
func BuildWriteLocalName(name string) []byte {
	var buf [248]byte
	if len(name) > 247 {
		name = name[:247]
	}
	copy(buf[:], name)
	return buildHCICommand(opcodeWriteLocalName, buf[:])
}

// BuildWriteClassOfDevice builds an HCI_Write_Class_of_Device command packet (3-byte little-endian CoD).
func BuildWriteClassOfDevice(cod uint32) []byte {
	params := []byte{
		byte(cod & 0xFF),
		byte((cod >> 8) & 0xFF),
		byte((cod >> 16) & 0xFF),
	}
	return buildHCICommand(opcodeWriteClassOfDev, params)
}

// BuildWriteScanEnable builds an HCI_Write_Scan_Enable command packet.
// scan=0x00 disables scanning; scan=0x03 enables both Inquiry Scan (discoverable) and Page Scan (connectable).
func BuildWriteScanEnable(scan byte) []byte {
	return buildHCICommand(opcodeWriteScanEnable, []byte{scan})
}

// BuildWriteSimplePairingMode builds an HCI_Write_Simple_Pairing_Mode command packet (1 = enabled).
func BuildWriteSimplePairingMode(enabled bool) []byte {
	var v byte
	if enabled {
		v = 1
	}
	return buildHCICommand(opcodeWriteSimplePair, []byte{v})
}

// BuildReadBufferSize builds an HCI_Read_Buffer_Size command packet.
func BuildReadBufferSize() []byte {
	return buildHCICommand(opcodeReadBufferSize, nil)
}

// BuildHostBufferSize builds an HCI_Host_Buffer_Size command packet.
func BuildHostBufferSize(aclLen uint16, scoLen byte, aclNum, scoNum uint16) []byte {
	var params [7]byte
	binary.LittleEndian.PutUint16(params[0:2], aclLen)
	params[2] = scoLen
	binary.LittleEndian.PutUint16(params[3:5], aclNum)
	binary.LittleEndian.PutUint16(params[5:7], scoNum)
	return buildHCICommand(opcodeHostBufferSize, params[:])
}

// BuildWriteLEHostSupport builds an HCI_Write_LE_Host_Support command packet.
func BuildWriteLEHostSupport(leSupported, simultaneous byte) []byte {
	return buildHCICommand(opcodeWriteLEHostSupport, []byte{leSupported, simultaneous})
}

// BuildWriteSecureConnectionsHostSupport builds an HCI_Write_Secure_Connections_Host_Support command packet.
func BuildWriteSecureConnectionsHostSupport(enabled bool) []byte {
	var v byte
	if enabled {
		v = 1
	}
	return buildHCICommand(opcodeWriteSecureConnHostSupport, []byte{v})
}

// BuildSetEventMask builds an HCI_Set_Event_Mask command packet.
func BuildSetEventMask(mask [8]byte) []byte {
	return buildHCICommand(opcodeSetEventMask, mask[:])
}

// BuildWritePageScanType builds an HCI_Write_Page_Scan_Type command packet (1 = interlaced).
func BuildWritePageScanType(scanType byte) []byte {
	return buildHCICommand(opcodeWritePageScanType, []byte{scanType})
}

// BuildWriteInquiryScanType builds an HCI_Write_Inquiry_Scan_Type command packet (1 = interlaced).
func BuildWriteInquiryScanType(scanType byte) []byte {
	return buildHCICommand(opcodeWriteInquiryScanType, []byte{scanType})
}

// BuildWritePageTimeout builds an HCI_Write_Page_Timeout command packet.
func BuildWritePageTimeout(slots uint16) []byte {
	var params [2]byte
	binary.LittleEndian.PutUint16(params[:], slots)
	return buildHCICommand(opcodeWritePageTimeout, params[:])
}

// BuildWriteDefaultLinkPolicy builds an HCI_Write_Default_Link_Policy_Settings command packet.
func BuildWriteDefaultLinkPolicy(settings uint16) []byte {
	var params [2]byte
	binary.LittleEndian.PutUint16(params[:], settings)
	return buildHCICommand(opcodeWriteDefaultLinkPolicy, params[:])
}

// BuildWriteLinkPolicy builds an HCI_Write_Link_Policy_Settings command packet.
func BuildWriteLinkPolicy(handle, settings uint16) []byte {
	var params [4]byte
	binary.LittleEndian.PutUint16(params[0:2], handle)
	binary.LittleEndian.PutUint16(params[2:4], settings)
	return buildHCICommand(opcodeWriteLinkPolicy, params[:])
}

// BuildWriteExtendedInquiryResponse builds an HCI_Write_Extended_Inquiry_Response packet
// carrying Complete Local Name (0x09) and Complete 16-bit Service Class UUIDs (0x03).
func BuildWriteExtendedInquiryResponse(name string, uuid16s []uint16) []byte {
	var eir [241]byte
	eir[0] = 1 // FEC_Required
	off := 1
	if len(name) > 0 {
		maxName := 200
		if len(name) > maxName {
			name = name[:maxName]
		}
		eir[off] = byte(1 + len(name))
		eir[off+1] = 0x09 // Complete Local Name
		copy(eir[off+2:], name)
		off += 2 + len(name)
	}
	if len(uuid16s) > 0 {
		maxUUIDs := (len(eir) - off - 2) / 2
		if len(uuid16s) > maxUUIDs && maxUUIDs >= 0 {
			uuid16s = uuid16s[:maxUUIDs]
		}
		if len(uuid16s) > 0 {
			eir[off] = byte(1 + 2*len(uuid16s))
			eir[off+1] = 0x03 // Complete List of 16-bit Service Class UUIDs
			for i, u := range uuid16s {
				binary.LittleEndian.PutUint16(eir[off+2+2*i:off+4+2*i], u)
			}
		}
	}
	return buildHCICommand(opcodeWriteEIR, eir[:])
}

// BuildWriteCurrentIACLAP builds an HCI_Write_Current_IAC_LAP command packet for GIAC (0x9E8B33).
func BuildWriteCurrentIACLAP() []byte {
	return buildHCICommand(opcodeWriteCurrentIACLAP, []byte{0x01, 0x33, 0x8B, 0x9E})
}

// BuildWriteInquiryScanActivity builds an HCI_Write_Inquiry_Scan_Activity command packet.
func BuildWriteInquiryScanActivity(interval, window uint16) []byte {
	var params [4]byte
	binary.LittleEndian.PutUint16(params[0:2], interval)
	binary.LittleEndian.PutUint16(params[2:4], window)
	return buildHCICommand(opcodeWriteInquiryScanActivity, params[:])
}

// BuildAcceptConnectionRequest builds an HCI_Accept_Connection_Request command packet.
func BuildAcceptConnectionRequest(addr [6]byte, role byte) []byte {
	var params [7]byte
	copy(params[0:6], addr[:])
	params[6] = role
	return buildHCICommand(opcodeAcceptConnectionRequest, params[:])
}

// BuildRejectConnectionRequest builds an HCI_Reject_Connection_Request command packet.
func BuildRejectConnectionRequest(addr [6]byte, reason byte) []byte {
	var params [7]byte
	copy(params[0:6], addr[:])
	params[6] = reason
	return buildHCICommand(opcodeRejectConnectionRequest, params[:])
}

// BuildDisconnect builds an HCI_Disconnect command packet.
func BuildDisconnect(handle uint16, reason byte) []byte {
	var params [3]byte
	binary.LittleEndian.PutUint16(params[0:2], handle)
	params[2] = reason
	return buildHCICommand(opcodeDisconnect, params[:])
}

// BuildChangeConnectionPacketType builds an HCI_Change_Connection_Packet_Type command packet.
func BuildChangeConnectionPacketType(handle, pktType uint16) []byte {
	var params [4]byte
	binary.LittleEndian.PutUint16(params[0:2], handle)
	binary.LittleEndian.PutUint16(params[2:4], pktType)
	return buildHCICommand(opcodeChangeConnectionPacketType, params[:])
}

// BuildReadRemoteSupportedFeatures builds an HCI_Read_Remote_Supported_Features command packet.
func BuildReadRemoteSupportedFeatures(handle uint16) []byte {
	var params [2]byte
	binary.LittleEndian.PutUint16(params[:], handle)
	return buildHCICommand(opcodeReadRemoteSupportedFeatures, params[:])
}

// BuildReadRemoteExtendedFeatures builds an HCI_Read_Remote_Extended_Features command packet.
func BuildReadRemoteExtendedFeatures(handle uint16, page byte) []byte {
	var params [3]byte
	binary.LittleEndian.PutUint16(params[0:2], handle)
	params[2] = page
	return buildHCICommand(opcodeReadRemoteExtendedFeatures, params[:])
}

// BuildRemoteNameRequest requests the peer's Bluetooth Classic friendly name via HCI Remote_Name_Request.
func BuildRemoteNameRequest(addr [6]byte) []byte {
	var params [10]byte
	copy(params[0:6], addr[:])
	params[6] = 0x01 // Page_Scan_Repetition_Mode: R1
	return buildHCICommand(opcodeRemoteNameRequest, params[:])
}

// BuildReadBDAddr requests the controller's public BD_ADDR.
func BuildReadBDAddr() []byte {
	return buildHCICommand(opcodeReadBDAddr, nil)
}

const (
	evtCommandComplete = 0x0e
	evtCommandStatus   = 0x0f
)

// commandResult matches a controller result to the command being configured.
// A successful Command Status only acknowledges acceptance. These write
// commands report completion with Command Complete.
func commandResult(packet []byte, opcode uint16) (status byte, done bool) {
	if len(packet) < 7 || packet[0] != hciPacketEvent ||
		packet[2] < 4 || len(packet) < 3+int(packet[2]) {
		return 0, false
	}
	switch packet[1] {
	case evtCommandComplete:
		if binary.LittleEndian.Uint16(packet[4:6]) == opcode {
			return packet[6], true
		}
	case evtCommandStatus:
		if binary.LittleEndian.Uint16(packet[5:7]) == opcode && packet[3] != 0 {
			return packet[3], true
		}
	}
	return 0, false
}
