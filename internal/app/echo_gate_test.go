package app

import (
	"testing"
	"time"
)

func TestShouldEchoGateModes(t *testing.T) {
	if gate, _ := shouldEchoGate(echoGateInput{Mode: "on", VolumeRaw: 140}); !gate {
		t.Fatalf("mode=on must gate")
	}
	if gate, _ := shouldEchoGate(echoGateInput{Mode: "off", VolumeRaw: 240, Latched: true}); gate {
		t.Fatalf("mode=off must not gate")
	}
}

func TestShouldEchoGateAdaptiveSignals(t *testing.T) {
	base := echoGateInput{
		Mode:          "auto",
		VolumeRaw:     220, // full valid 120..220 range stays full-duplex
		WakeConnected: true,
		AEC:           "engaged",
		ErleWinDB:     17.5,
		ErleCumDB:     15.0,
	}
	if gate, why := shouldEchoGate(base); gate {
		t.Fatalf("valid 120..220 range with AEC engaged should stay full-duplex, got gate=true (%s)", why)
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

	latched := base
	latched.Latched = true
	if gate, why := shouldEchoGate(latched); !gate || why != "interrupt-latch" {
		t.Fatalf("latched session should gate, got (%v, %q)", gate, why)
	}
}

func TestEchoInterruptTracker(t *testing.T) {
	var tr echoInterruptTracker
	t0 := time.Now()

	if tr.record(t0) {
		t.Fatalf("first interrupt should not latch")
	}
	if tr.record(t0.Add(12 * time.Second)) {
		t.Fatalf("interrupt after window should reset, not latch")
	}
	tLatch := t0.Add(16 * time.Second)
	if !tr.record(tLatch) {
		t.Fatalf("second interrupt within 10s should latch")
	}
	if !tr.isLatched(tLatch.Add(5 * time.Second)) {
		t.Fatalf("expected latched=true inside cooldown")
	}
	if tr.isLatched(tLatch.Add(21 * time.Second)) {
		t.Fatalf("expected latch to auto-expire after 20s")
	}
	tr.reset()
	if tr.isLatched(tLatch) || tr.count != 0 {
		t.Fatalf("reset should clear state")
	}
}
