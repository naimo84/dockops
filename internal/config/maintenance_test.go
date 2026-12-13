package config

import (
	"strings"
	"testing"
	"time"
)

func TestMaintenanceWindowActive(t *testing.T) {
	sunday := MaintenanceWindow{Every: []string{"Sunday"}, Start: "06:00", Duration: Duration(2*time.Hour + 30*time.Minute)}
	berlin := MaintenanceWindow{Every: []string{"sunday"}, Start: "07:00", Duration: Duration(time.Hour), Timezone: "Europe/Berlin"}
	night := MaintenanceWindow{Every: []string{"saturday"}, Start: "23:00", Duration: Duration(2 * time.Hour)}
	daily := MaintenanceWindow{Start: "02:00", Duration: Duration(10 * time.Minute)}
	utc := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	cases := []struct {
		name string
		w    MaintenanceWindow
		at   string
		want bool
	}{
		{"start inclusive", sunday, "2026-12-13T06:00:00Z", true},
		{"inside", sunday, "2026-12-13T07:08:12Z", true},
		{"end exclusive", sunday, "2026-12-13T08:30:00Z", false},
		{"before", sunday, "2026-12-13T05:59:59Z", false},
		{"other weekday", sunday, "2026-12-14T07:00:00Z", false},
		{"timezone: 06:30 UTC is 07:30 CET", berlin, "2026-12-13T06:30:00Z", true},
		{"timezone: 07:30 UTC is 08:30 CET", berlin, "2026-12-13T07:30:00Z", false},
		{"crosses midnight, before", night, "2026-12-12T23:30:00Z", true},
		{"crosses midnight, after", night, "2026-12-13T00:30:00Z", true},
		{"crosses midnight, ended", night, "2026-12-13T01:00:00Z", false},
		{"empty every is daily", daily, "2026-12-16T02:05:00Z", true},
		{"invalid start never matches", MaintenanceWindow{Start: "6 Uhr", Duration: Duration(time.Hour)}, "2026-12-13T06:30:00Z", false},
	}
	for _, c := range cases {
		if got := c.w.Active(utc(c.at)); got != c.want {
			t.Errorf("%s: Active(%s) = %v, want %v", c.name, c.at, got, c.want)
		}
	}
}

func TestNotificationsMaintenanceLoaded(t *testing.T) {
	cfg, err := loadWithNotifications(t, `notifications:
  maintenance:
    - every: [sunday]
      start: "06:00"
      duration: 2h30m
      timezone: UTC
  destinations:
    - type: webhook
      url: https://example.invalid/hook
`)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	m := cfg.Notifications.Maintenance
	if len(m) != 1 || m[0].Start != "06:00" || time.Duration(m[0].Duration) != 150*time.Minute {
		t.Fatalf("Maintenance = %+v", m)
	}
}

func TestNotificationsMaintenanceRejected(t *testing.T) {
	cases := map[string]string{
		"start":    `{start: "6:00 Uhr", duration: 1h}`,
		"duration": `{start: "06:00", duration: 25h}`,
		"timezone": `{start: "06:00", duration: 1h, timezone: Mars/Base}`,
		"every[0]": `{every: [sonntag], start: "06:00", duration: 1h}`,
	}
	for field, window := range cases {
		_, err := loadWithNotifications(t, "notifications:\n  maintenance:\n    - "+window+"\n  destinations:\n    - type: webhook\n      url: https://example.invalid/hook\n")
		if err == nil || !strings.Contains(err.Error(), "notifications.maintenance[0]."+field) {
			t.Errorf("%s: Load() error = %v, want it to name the field", field, err)
		}
	}
}
