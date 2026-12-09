// Package unitconv converts between everyday units — imperial
// units common in US life (oz, fl oz, psi, °F, sq ft) and metric /
// Chinese units (克, 斤, 毫升, 摄氏度, 平方米). Conversion is exact
// arithmetic done locally; a language model should never have to
// do it mentally. The classic trap is covered explicitly: "oz" is
// a weight (28.35 g) while "fl oz" is a volume (29.57 ml).
package unitconv

import (
	"fmt"
	"math"
	"strings"
)

// dimension groups share a base unit; factor converts to the base.
var linear = map[string]map[string]float64{
	"mass": { // base: gram
		"g": 1, "克": 1, "gram": 1,
		"kg": 1000, "千克": 1000, "公斤": 1000, "kilogram": 1000,
		"斤": 500, "两": 50,
		"oz": 28.349523125, "盎司": 28.349523125, "ounce": 28.349523125,
		"lb": 453.59237, "磅": 453.59237, "pound": 453.59237,
		"mg": 0.001, "毫克": 0.001,
		"t": 1000000, "吨": 1000000,
	},
	"volume": { // base: millilitre
		"ml": 1, "毫升": 1, "milliliter": 1,
		"l": 1000, "升": 1000, "liter": 1000, "litre": 1000,
		"fl oz": 29.5735295625, "液盎司": 29.5735295625, "液体盎司": 29.5735295625, "fluid ounce": 29.5735295625,
		"cup": 236.5882365, "杯": 236.5882365,
		"tbsp": 14.78676478125, "汤匙": 14.78676478125, "大勺": 14.78676478125, "tablespoon": 14.78676478125,
		"tsp": 4.92892159375, "茶匙": 4.92892159375, "小勺": 4.92892159375, "teaspoon": 4.92892159375,
		"gal": 3785.411784, "gallon": 3785.411784, "加仑": 3785.411784,
		"pt": 473.176473, "pint": 473.176473, "品脱": 473.176473,
		"qt": 946.352946, "quart": 946.352946, "夸脱": 946.352946,
	},
	"length": { // base: metre
		"m": 1, "米": 1, "meter": 1, "metre": 1,
		"cm": 0.01, "厘米": 0.01, "centimeter": 0.01,
		"mm": 0.001, "毫米": 0.001,
		"km": 1000, "公里": 1000, "千米": 1000, "kilometer": 1000,
		"in": 0.0254, "inch": 0.0254, "英寸": 0.0254, "\"": 0.0254,
		"ft": 0.3048, "foot": 0.3048, "feet": 0.3048, "英尺": 0.3048,
		"yd": 0.9144, "yard": 0.9144, "码": 0.9144,
		"mi": 1609.344, "mile": 1609.344, "英里": 1609.344,
	},
	"area": { // base: square metre
		"m2": 1, "sqm": 1, "平方米": 1, "平米": 1,
		"sqft": 0.09290304, "sq ft": 0.09290304, "平方英尺": 0.09290304, "平方尺": 0.09290304,
		"acre": 4046.8564224, "英亩": 4046.8564224,
		"mu": 666.6666667, "亩": 666.6666667,
		"ha": 10000, "公顷": 10000, "hectare": 10000,
		"km2": 1000000, "平方公里": 1000000,
	},
	"speed": { // base: km/h
		"kmh": 1, "km/h": 1, "公里每小时": 1, "千米每小时": 1,
		"mph": 1.609344, "英里每小时": 1.609344,
		"ms": 3.6, "m/s": 3.6, "米每秒": 3.6,
	},
	"pressure": { // base: kPa
		"kpa": 1, "千帕": 1,
		"psi": 6.894757, "磅力每平方英寸": 6.894757,
		"bar": 100, "巴": 100,
		"atm": 101.325, "大气压": 101.325,
		"mpa": 1000, "兆帕": 1000,
	},
}

var temperatureUnits = map[string]bool{
	"c": true, "摄氏度": true, "摄氏": true, "celsius": true,
	"f": true, "华氏度": true, "华氏": true, "fahrenheit": true,
	"k": true, "开尔文": true, "kelvin": true,
}

func normalize(unit string) string {
	u := strings.ToLower(strings.TrimSpace(unit))
	u = strings.ReplaceAll(u, "°", "")
	u = strings.Join(strings.Fields(u), " ")
	return u
}

func dimensionOf(unit string) (string, float64, bool) {
	for dim, table := range linear {
		if f, ok := table[unit]; ok {
			return dim, f, true
		}
	}
	return "", 0, false
}

// Convert converts value from one unit to another. Units may be
// English codes or Chinese names. It errors on unknown units and
// on cross-dimension conversions.
func Convert(value float64, fromUnit, toUnit string) (float64, error) {
	from := normalize(fromUnit)
	to := normalize(toUnit)
	if from == "" || to == "" {
		return 0, fmt.Errorf("unitconv: 单位不能为空")
	}
	if temperatureUnits[from] || temperatureUnits[to] {
		if !temperatureUnits[from] || !temperatureUnits[to] {
			return 0, fmt.Errorf("unitconv: %s 与 %s 不是同一类单位", fromUnit, toUnit)
		}
		return convertTemperature(value, from, to), nil
	}
	fromDim, fromFactor, okFrom := dimensionOf(from)
	toDim, toFactor, okTo := dimensionOf(to)
	if !okFrom {
		return 0, fmt.Errorf("unitconv: 不认识的单位 %q", fromUnit)
	}
	if !okTo {
		return 0, fmt.Errorf("unitconv: 不认识的单位 %q", toUnit)
	}
	if fromDim != toDim {
		return 0, fmt.Errorf("unitconv: %s 与 %s 不是同一类单位，不能换算", fromUnit, toUnit)
	}
	return value * fromFactor / toFactor, nil
}

func convertTemperature(v float64, from, to string) float64 {
	var c float64 // via Celsius
	switch from {
	case "c", "摄氏度", "摄氏", "celsius":
		c = v
	case "f", "华氏度", "华氏", "fahrenheit":
		c = (v - 32) * 5 / 9
	case "k", "开尔文", "kelvin":
		c = v - 273.15
	}
	switch to {
	case "c", "摄氏度", "摄氏", "celsius":
		return c
	case "f", "华氏度", "华氏", "fahrenheit":
		return c*9/5 + 32
	case "k", "开尔文", "kelvin":
		return c + 273.15
	}
	return math.NaN()
}

// Format renders a conversion result for speech: up to 4
// significant figures, trailing zeros trimmed.
func Format(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.4g", v)
}
