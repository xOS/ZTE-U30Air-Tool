package app

import "testing"

func TestBatteryIndicatorThresholds(t *testing.T) {
	policy := defaultBatteryIndicator
	for _, tt := range []struct {
		temperature any
		previous    string
		want        string
	}{
		{nil, "red", ""},
		{255.0, "red", ""},
		{44.9, "", ""},
		{45.0, "", "orange"},
		{49.9, "orange", "orange"},
		{50.0, "orange", "red"},
		{48.1, "red", "red"},
		{48.0, "red", "orange"},
		{43.1, "orange", "orange"},
		{43.0, "orange", ""},
		{42.0, "red", ""},
	} {
		if got := indicatorLevel(policy, tt.temperature, tt.previous); got != tt.want {
			t.Errorf("temperature=%v previous=%q got=%q want=%q", tt.temperature, tt.previous, got, tt.want)
		}
	}
	policy.Enabled = false
	if got := indicatorLevel(policy, 55.0, "red"); got != "" {
		t.Errorf("disabled indicator retained %q", got)
	}
}

func TestBatteryIndicatorPolicyValidation(t *testing.T) {
	if !validIndicatorPolicy(defaultBatteryIndicator) {
		t.Fatal("default policy is invalid")
	}
	for _, policy := range []batteryIndicatorPolicy{
		{Enabled: true, High: 29, Critical: 50}, {Enabled: true, High: 50, Critical: 50}, {Enabled: true, High: 45, Critical: 46}, {Enabled: true, High: 64, Critical: 65}, {Enabled: true, High: 45, Critical: 66},
	} {
		if validIndicatorPolicy(policy) {
			t.Errorf("accepted invalid thresholds %+v", policy)
		}
	}
}

func TestBatteryLampPriorityAndCapacityBoundaries(t *testing.T) {
	policy := defaultBatteryIndicator
	for _, tc := range []struct {
		percent float64
		state   string
		thermal string
		want    string
	}{
		{0, "Discharging", "", "low"},
		{20, "Charging", "", "low"},
		{21, "Charging", "", "charge-flash"},
		{21, "Discharging", "", "mid"},
		{60, "Not charging", "", "mid"},
		{61, "Discharging", "", "upper"},
		{100, "Full", "", "upper"},
		{17, "Charging", "orange", "low"},
		{17, "Charging", "red", "red"},
		{61, "Charging", "orange", "orange"},
	} {
		got := policy.lampLevel(tc.thermal, object{"percent": tc.percent, "state": tc.state})
		if got != tc.want {
			t.Errorf("battery %.0f%%, %s, %s: got %q; want %q", tc.percent, tc.state, tc.thermal, got, tc.want)
		}
	}
	policy.LowMax, policy.MidMax = 15, 65
	if got := policy.capacityLevel(float64(20)); got != "mid" {
		t.Fatalf("customized thresholds returned %q at 20%%", got)
	}
}
