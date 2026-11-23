package googlecalendar

import (
	"encoding/json"
	"strings"
	"testing"

	calendar "google.golang.org/api/calendar/v3"
)

func TestAllDayRange(t *testing.T) {
	start, end, err := AllDayRange("2026-11-26", "")
	if err != nil || start != "2026-11-26" || end != "2026-11-27" {
		t.Fatalf("single day: got %q %q %v", start, end, err)
	}
	start, end, err = AllDayRange("2026-11-26", "2026-11-28")
	if err != nil || start != "2026-11-26" || end != "2026-11-28" {
		t.Fatalf("two days: got %q %q %v", start, end, err)
	}
	if _, _, err := AllDayRange("2026-11-26", "2026-11-26"); err == nil {
		t.Fatal("expected error when end is not after start")
	}
	if _, _, err := AllDayRange("2026-11-26 09:00", ""); err == nil {
		t.Fatal("expected error for a timed start")
	}
}

func TestApplyEventFieldUpdatesConvertsToAllDay(t *testing.T) {
	event := &calendar.Event{
		Start: &calendar.EventDateTime{DateTime: "2026-11-26T00:00:00+02:00", TimeZone: "Asia/Jerusalem"},
		End:   &calendar.EventDateTime{DateTime: "2026-11-27T00:00:00+02:00", TimeZone: "Asia/Jerusalem"},
	}
	err := ApplyEventFieldUpdates(event, []EventFieldUpdate{
		{Field: "start", Value: "2026-11-26"},
		{Field: "end", Value: "2026-11-27"},
	}, "Asia/Jerusalem")
	if err != nil {
		t.Fatal(err)
	}
	if event.Start.Date != "2026-11-26" || event.Start.DateTime != "" || event.Start.TimeZone != "" {
		t.Fatalf("start not all-day: %+v", event.Start)
	}
	if event.End.Date != "2026-11-27" || event.End.DateTime != "" {
		t.Fatalf("end not all-day: %+v", event.End)
	}
}

func TestApplyEventFieldUpdatesRejectsMixedStartEnd(t *testing.T) {
	event := &calendar.Event{
		Start: &calendar.EventDateTime{DateTime: "2026-11-26T09:00:00+02:00"},
		End:   &calendar.EventDateTime{DateTime: "2026-11-26T10:00:00+02:00"},
	}
	err := ApplyEventFieldUpdates(event, []EventFieldUpdate{{Field: "start", Value: "2026-11-26"}}, "Asia/Jerusalem")
	if err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("expected mixed start/end error, got %v", err)
	}
}

func TestApplyEventFieldUpdatesSendsUseDefaultFalseWithOverrides(t *testing.T) {
	event := &calendar.Event{
		Start: &calendar.EventDateTime{DateTime: "2026-11-26T09:00:00+02:00"},
		End:   &calendar.EventDateTime{DateTime: "2026-11-26T10:00:00+02:00"},
		Reminders: &calendar.EventReminders{
			Overrides: []*calendar.EventReminder{{Method: "popup", Minutes: 30}},
		},
	}
	if err := ApplyEventFieldUpdates(event, []EventFieldUpdate{{Field: "summary", Value: "x"}}, "Asia/Jerusalem"); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(event.Reminders)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"useDefault":false`) {
		t.Fatalf("useDefault=false not sent: %s", raw)
	}
}

func TestApplyEventFieldUpdatesKeepsDefaultReminders(t *testing.T) {
	event := &calendar.Event{Reminders: &calendar.EventReminders{UseDefault: true}}
	if err := ApplyEventFieldUpdates(event, []EventFieldUpdate{{Field: "summary", Value: "x"}}, "Asia/Jerusalem"); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(event.Reminders)
	if !strings.Contains(string(raw), `"useDefault":true`) || strings.Contains(string(raw), "overrides") {
		t.Fatalf("unexpected reminders: %s", raw)
	}
}
