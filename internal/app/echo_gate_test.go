package app

import "testing"

func TestShouldEchoGateModes(t *testing.T) {
	if gate, _ := shouldEchoGate(echoGateInput{Mode: "on", VolumeRaw: 140}); !gate {
		t.Fatalf("mode=on must gate")
	}
	if gate, _ := shouldEchoGate(echoGateInput{Mode: "off", VolumeRaw: 240}); gate {
		t.Fatalf("mode=off must not gate")
	}
}

func TestShouldEchoGateDeterministicPolicy(t *testing.T) {
	base := echoGateInput{
		Mode:          "auto",
		VolumeRaw:     220, // full valid 120..220 range stays full-duplex
		WakeConnected: true,
		AEC:           "engaged",
	}
	if gate, why := shouldEchoGate(base); gate {
		t.Fatalf("valid 120..220 range with AEC engaged must stay full-duplex, got gate=true (%s)", why)
	}

	overdrive := base
	overdrive.VolumeRaw = 221
	if gate, why := shouldEchoGate(overdrive); !gate || why != "high-volume" {
		t.Fatalf("volume > 220 should gate, got (%v, %q)", gate, why)
	}

	aecOff := base
	aecOff.AEC = "off"
	if gate, why := shouldEchoGate(aecOff); !gate || why != "aec-off" {
		t.Fatalf("aec=off should gate, got (%v, %q)", gate, why)
	}
}
