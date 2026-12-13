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

func TestSetOwnResponse(t *testing.T) {
	event := &calendar.Event{Id: "e1", Attendees: []*calendar.EventAttendee{
		{Email: "organizer@example.com", Organizer: true, ResponseStatus: "accepted"},
		{Email: "me@example.com", Self: true, ResponseStatus: "needsAction"},
	}}
	if err := SetOwnResponse(event, "accepted"); err != nil {
		t.Fatal(err)
	}
	if event.Attendees[1].ResponseStatus != "accepted" || event.Attendees[0].ResponseStatus != "accepted" {
		t.Fatalf("unexpected attendees %+v %+v", event.Attendees[0], event.Attendees[1])
	}
	if err := SetOwnResponse(&calendar.Event{Id: "e2"}, "accepted"); err == nil {
		t.Fatal("an event without the owner as attendee must fail")
	}
}

func TestApplyEventFieldUpdatesRemovesAttendee(t *testing.T) {
	event := &calendar.Event{Attendees: []*calendar.EventAttendee{{Email: "a@example.com"}, {Email: "B@example.com"}}}
	if err := ApplyEventFieldUpdates(event, []EventFieldUpdate{{Field: "remove-attendee", Value: "b@example.com"}}, "Asia/Jerusalem"); err != nil {
		t.Fatal(err)
	}
	if len(event.Attendees) != 1 || event.Attendees[0].Email != "a@example.com" {
		t.Fatalf("unexpected attendees %+v", event.Attendees)
	}
	if err := ApplyEventFieldUpdates(event, []EventFieldUpdate{{Field: "remove-attendee", Value: "a@example.com"}}, "Asia/Jerusalem"); err != nil {
		t.Fatal(err)
	}
	if len(event.Attendees) != 0 {
		t.Fatalf("the last guest must go too: %+v", event.Attendees)
	}
	if err := ApplyEventFieldUpdates(event, []EventFieldUpdate{{Field: "remove-attendee", Value: "c@example.com"}}, "Asia/Jerusalem"); err == nil {
		t.Fatal("removing someone who is not a guest must fail")
	}
}
