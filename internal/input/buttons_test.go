package input

import "testing"

const mainlineDevices = `I: Bus=0019 Vendor=0001 Product=0001 Version=0100
N: Name="keys"
P: Phys=adc-keys/input0
S: Sysfs=/devices/platform/keys/input/input0
U: Uniq=
H: Handlers=kbd event0
B: PROP=0
B: EV=3
B: KEY=1e000000000000 0

I: Bus=0003 Vendor=1234 Product=5678 Version=0111
N: Name="Some Keyboard"
P: Phys=usb/input0
H: Handlers=sysrq kbd event1
B: EV=120013
B: KEY=1e000000000000 0
`

func TestParseInputDevicesMainline(t *testing.T) {
	if got := parseInputDevices(mainlineDevices); got != "/dev/input/event0" {
		t.Fatalf("got %q, want /dev/input/event0", got)
	}
}

func TestParseInputDevicesNoMatch(t *testing.T) {
	// Same KEY bitmap but not the adc-keys device: no match.
	only := "N: Name=\"Some Keyboard\"\nP: Phys=usb/input0\nH: Handlers=kbd event1\nB: KEY=1e000000000000 0\n"
	if got := parseInputDevices(only); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
	// adc-keys phys but missing button codes: no match.
	missing := "N: Name=\"keys\"\nP: Phys=adc-keys/input0\nH: Handlers=kbd event3\nB: KEY=0 0\n"
	if got := parseInputDevices(missing); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

func TestKeyBitmapHas(t *testing.T) {
	// 0x1e000000000000 in the high word = bits 113..116.
	if !keyBitmapHas("1e000000000000 0", 113, 114, 115, 116) {
		t.Fatal("expected 113..116 present")
	}
	if keyBitmapHas("1e000000000000 0", 112) {
		t.Fatal("112 should be absent")
	}
	if keyBitmapHas("", 113) {
		t.Fatal("empty bitmap should not match")
	}
}
