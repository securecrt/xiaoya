package app

import (
	"testing"
	"time"
)

func TestShouldEchoGateModes(t *testing.T) {
	if gate, _ := shouldEchoGate(echoGateInput{Mode: "on", VolumeRaw: 140}); !gate {
		t.Fatalf("mode=on must gate")
	}
	if gate, _ := shouldEchoGate(echoGateInput{Mode: "off", VolumeRaw: 220, Latched: true}); gate {
		t.Fatalf("mode=off must not gate")
	}
}

func TestShouldEchoGateAdaptiveSignals(t *testing.T) {
	base := echoGateInput{
		Mode:          "auto",
		VolumeRaw:     165,
		WakeConnected: true,
		AEC:           "engaged",
		ErleWinDB:     14.5,
		ErleCumDB:     12.0,
	}
	if gate, why := shouldEchoGate(base); gate {
		t.Fatalf("healthy low-vol AEC should stay full-duplex, got gate=true (%s)", why)
	}

	highVol := base
	highVol.VolumeRaw = 180
	if gate, why := shouldEchoGate(highVol); !gate || why != "high-volume" {
		t.Fatalf("high volume should gate, got (%v, %q)", gate, why)
	}

	lowERLE := base
	lowERLE.ErleWinDB = 2.1
	if gate, why := shouldEchoGate(lowERLE); !gate || why != "low-erle-win" {
		t.Fatalf("low erle_win should gate, got (%v, %q)", gate, why)
	}

	lowCum := base
	lowCum.ErleWinDB = 0
	lowCum.ErleCumDB = 5.5
	if gate, why := shouldEchoGate(lowCum); !gate || why != "low-erle-cum" {
		t.Fatalf("low erle_cum with zero window should gate, got (%v, %q)", gate, why)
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
	// Outside 15s window resets count.
	if tr.record(t0.Add(20 * time.Second)) {
		t.Fatalf("interrupt after window should reset, not latch")
	}
	// Second interrupt within 15s latches.
	if !tr.record(t0.Add(25 * time.Second)) {
		t.Fatalf("second interrupt within 15s should latch")
	}
	if !tr.latched {
		t.Fatalf("expected latched=true")
	}
	// Subsequent calls do not re-trigger transition.
	if tr.record(t0.Add(26 * time.Second)) {
		t.Fatalf("already latched should return false")
	}
	tr.reset()
	if tr.latched || tr.count != 0 {
		t.Fatalf("reset should clear state")
	}
}
