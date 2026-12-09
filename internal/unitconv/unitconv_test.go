package unitconv

import (
	"math"
	"testing"
)

func TestConvert(t *testing.T) {
	cases := []struct {
		value    float64
		from, to string
		want     float64
	}{
		{1, "oz", "g", 28.349523125},      // weight ounce
		{1, "fl oz", "ml", 29.5735295625}, // fluid ounce is a different thing
		{1, "盎司", "克", 28.349523125},      // Chinese alias, weight
		{1, "液盎司", "毫升", 29.5735295625},   // Chinese alias, volume
		{36, "psi", "bar", 2.4821105},     // tyre pressure
		{36, "psi", "kpa", 248.211},       // ditto
		{100, "f", "c", 37.7777778},       // temperature
		{0, "c", "f", 32},                 // temperature
		{1, "斤", "g", 500},                // Chinese market unit
		{60, "mph", "kmh", 96.56064},      // speed
		{1000, "sqft", "平方米", 92.90304},   // house area
		{5, "英里", "公里", 8.04672},          // length, Chinese names
		{1, "cup", "ml", 236.5882365},     // kitchen volume
	}
	for _, tc := range cases {
		got, err := Convert(tc.value, tc.from, tc.to)
		if err != nil {
			t.Errorf("Convert(%v, %q, %q): %v", tc.value, tc.from, tc.to, err)
			continue
		}
		if math.Abs(got-tc.want) > 0.001 {
			t.Errorf("Convert(%v, %q, %q) = %v, want %v", tc.value, tc.from, tc.to, got, tc.want)
		}
	}
}

func TestConvertErrors(t *testing.T) {
	if _, err := Convert(1, "oz", "ml"); err == nil {
		t.Error("oz (weight) to ml (volume) must fail")
	}
	if _, err := Convert(1, "furlong", "m"); err == nil {
		t.Error("unknown unit must fail")
	}
	if _, err := Convert(1, "c", "km"); err == nil {
		t.Error("temperature to length must fail")
	}
}
