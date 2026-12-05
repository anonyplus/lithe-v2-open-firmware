package control

import "testing"

func TestParseProcNetWireless(t *testing.T) {
	sample := `Inter-| sta-|   Quality        |   Discarded packets               | Missed | WE
 face | tus | link level noise |  nwid  crypt   frag  retry   misc | beacon | 22
 wlan0: 0002    5.  -49.  -92.       0      0 1258435   2097      9        0
 wlan1: 0002    0.  -256.  -256.       0      0      0      0      0        0
`
	sig, ok := ParseProcNetWireless(sample, "wlan0")
	if !ok {
		t.Fatal("expected wlan0 signal to parse")
	}
	if sig.RSSIDbm != -49 || sig.NoiseDbm != -92 || sig.LinkQuality != 5 || sig.SignalPct != 100 {
		t.Fatalf("unexpected wlan0 signal: %+v", sig)
	}
	if _, ok := ParseProcNetWireless(sample, "wlan1"); ok {
		t.Fatal("expected disconnected wlan1 (-256 dBm) to return ok=false")
	}
	if _, ok := ParseProcNetWireless(sample, "eth0"); ok {
		t.Fatal("expected missing interface to return ok=false")
	}

	weakSample := " wlan0: 0002    2.  -78.  -90.  0 0 0 0 0 0\n"
	weak, ok := ParseProcNetWireless(weakSample, "wlan0")
	if !ok || weak.SignalPct != 30 {
		t.Fatalf("unexpected weak signal: ok=%v sig=%+v", ok, weak)
	}
}
