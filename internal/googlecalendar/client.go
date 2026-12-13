package googlecalendar

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/skamensky/google-automation/internal/cache"
	"github.com/skamensky/google-automation/internal/googleauth"
	calendar "google.golang.org/api/calendar/v3"
)

type Config struct {
	CredentialsFile string
	TokenFile       string
	NoBrowser       bool
	Cache           cache.Config
}

type Client struct {
	service *calendar.Service
}

type ListCalendarsOptions struct{}

type CreateEventOptions struct {
	CalendarID  string
	Summary     string
	Start       string
	End         string
	TimeZone    string
	Attendees   []string
	SendUpdates string
	// AllDay makes Start and End calendar dates (YYYY-MM-DD). End is
	// exclusive, as in the Calendar API: a one-day event on the 26th ends on
	// the 27th. An empty End means a single day.
	AllDay bool
}

type ListEventsOptions struct {
	CalendarID   string
	TimeMin      string
	TimeMax      string
	Query        string
	Attendees    []string
	MaxResults   int64
	ShowDeleted  bool
	SingleEvents bool
	OrderBy      string
}

type GetEventOptions struct {
	CalendarID string
	EventID    string
}

type DeleteEventOptions struct {
	CalendarID  string
	EventID     string
	SendUpdates string
}

type EventFieldUpdate struct {
	Field string
	Value string
}

type UpdateEventOptions struct {
	CalendarID  string
	EventID     string
	Fields      []EventFieldUpdate
	TimeZone    string
	SendUpdates string
}

type FreeBusyOptions struct {
	TimeMin     string
	TimeMax     string
	TimeZone    string
	CalendarIDs []string
}

func Scopes() []string {
	return []string{calendar.CalendarScope}
}

func NewClient(ctx context.Context, cfg Config) (*Client, error) {
	httpClient, err := googleauth.NewClient(ctx, googleauth.Config{
		CredentialsFile: cfg.CredentialsFile,
		TokenFile:       cfg.TokenFile,
		Scopes:          Scopes(),
		NoBrowser:       cfg.NoBrowser,
	})
	if err != nil {
		return nil, err
	}

	service, err := calendar.New(httpClient)
	if err != nil {
		return nil, fmt.Errorf("create calendar service: %w", err)
	}

	return &Client{service: service}, nil
}

func (c *Client) ListCalendars(ctx context.Context, _ ListCalendarsOptions) ([]*calendar.CalendarListEntry, error) {
	var calendars []*calendar.CalendarListEntry
	var pageToken string
	for {
		call := c.service.CalendarList.List().Context(ctx)
		if pageToken != "" {
			call.PageToken(pageToken)
		}
		resp, err := call.Do()
		if err != nil {
			return nil, fmt.Errorf("list calendars: %w", err)
		}
		calendars = append(calendars, resp.Items...)
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return calendars, nil
}

func (c *Client) CreateEvent(ctx context.Context, opts CreateEventOptions) (*calendar.Event, error) {
	if opts.CalendarID == "" {
		opts.CalendarID = "primary"
	}
	if opts.Summary == "" {
		return nil, fmt.Errorf("summary is required")
	}
	if opts.Start == "" {
		return nil, fmt.Errorf("start is required")
	}
	if opts.End == "" && !opts.AllDay {
		return nil, fmt.Errorf("end is required")
	}
	if opts.TimeZone == "" {
		opts.TimeZone = "Asia/Jerusalem"
	}
	if opts.SendUpdates == "" {
		opts.SendUpdates = "all"
	}

	attendees := make([]*calendar.EventAttendee, 0, len(opts.Attendees))
	for _, email := range opts.Attendees {
		if email == "" {
			continue
		}
		attendees = append(attendees, &calendar.EventAttendee{Email: email})
	}

	event := &calendar.Event{
		Summary:   opts.Summary,
		Attendees: attendees,
	}
	if opts.AllDay {
		start, end, err := AllDayRange(opts.Start, opts.End)
		if err != nil {
			return nil, err
		}
		event.Start = &calendar.EventDateTime{Date: start}
		event.End = &calendar.EventDateTime{Date: end}
	} else {
		event.Start = &calendar.EventDateTime{DateTime: opts.Start, TimeZone: opts.TimeZone}
		event.End = &calendar.EventDateTime{DateTime: opts.End, TimeZone: opts.TimeZone}
	}

	created, err := c.service.Events.Insert(opts.CalendarID, event).
		SendUpdates(opts.SendUpdates).
		Context(ctx).
		Do()
	if err != nil {
		return nil, fmt.Errorf("create calendar event: %w", err)
	}
	return created, nil
}

func (c *Client) ListEvents(ctx context.Context, opts ListEventsOptions) ([]*calendar.Event, error) {
	if opts.CalendarID == "" {
		opts.CalendarID = "primary"
	}
	if opts.MaxResults <= 0 {
		opts.MaxResults = 50
	}
	if !opts.SingleEvents {
		opts.SingleEvents = true
	}
	if opts.OrderBy == "" {
		opts.OrderBy = "startTime"
	}

	var events []*calendar.Event
	var pageToken string
	for {
		call := c.service.Events.List(opts.CalendarID).
			MaxResults(opts.MaxResults).
			ShowDeleted(opts.ShowDeleted).
			SingleEvents(opts.SingleEvents).
			Context(ctx)
		if opts.OrderBy != "" {
			call.OrderBy(opts.OrderBy)
		}
		if opts.TimeMin != "" {
			call.TimeMin(opts.TimeMin)
		}
		if opts.TimeMax != "" {
			call.TimeMax(opts.TimeMax)
		}
		if opts.Query != "" {
			call.Q(opts.Query)
		}
		if pageToken != "" {
			call.PageToken(pageToken)
		}

		resp, err := call.Do()
		if err != nil {
			return nil, fmt.Errorf("list calendar events: %w", err)
		}
		for _, event := range resp.Items {
			if eventMatchesAttendees(event, opts.Attendees) {
				events = append(events, event)
			}
		}
		if resp.NextPageToken == "" || int64(len(events)) >= opts.MaxResults {
			break
		}
		pageToken = resp.NextPageToken
	}
	if int64(len(events)) > opts.MaxResults {
		events = events[:opts.MaxResults]
	}
	return events, nil
}

func (c *Client) GetEvent(ctx context.Context, opts GetEventOptions) (*calendar.Event, error) {
	if opts.CalendarID == "" {
		opts.CalendarID = "primary"
	}
	if opts.EventID == "" {
		return nil, fmt.Errorf("event ID is required")
	}

	event, err := c.service.Events.Get(opts.CalendarID, opts.EventID).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("get calendar event %q: %w", opts.EventID, err)
	}
	return event, nil
}

func (c *Client) UpdateEvent(ctx context.Context, opts UpdateEventOptions) (*calendar.Event, error) {
	if opts.CalendarID == "" {
		opts.CalendarID = "primary"
	}
	if opts.EventID == "" {
		return nil, fmt.Errorf("event ID is required")
	}
	if opts.TimeZone == "" {
		opts.TimeZone = "Asia/Jerusalem"
	}
	if opts.SendUpdates == "" {
		opts.SendUpdates = "all"
	}
	if len(opts.Fields) == 0 {
		return nil, fmt.Errorf("at least one --field is required")
	}

	event, err := c.GetEvent(ctx, GetEventOptions{CalendarID: opts.CalendarID, EventID: opts.EventID})
	if err != nil {
		return nil, err
	}
	if err := ApplyEventFieldUpdates(event, opts.Fields, opts.TimeZone); err != nil {
		return nil, err
	}

	updated, err := c.service.Events.Update(opts.CalendarID, opts.EventID, event).
		SendUpdates(opts.SendUpdates).
		Context(ctx).
		Do()
	if err != nil {
		return nil, fmt.Errorf("update calendar event %q: %w", opts.EventID, err)
	}
	return updated, nil
}

func (c *Client) DeleteEvent(ctx context.Context, opts DeleteEventOptions) error {
	if opts.CalendarID == "" {
		opts.CalendarID = "primary"
	}
	if opts.EventID == "" {
		return fmt.Errorf("event ID is required")
	}
	if opts.SendUpdates == "" {
		opts.SendUpdates = "all"
	}

	if err := c.service.Events.Delete(opts.CalendarID, opts.EventID).
		SendUpdates(opts.SendUpdates).
		Context(ctx).
		Do(); err != nil {
		return fmt.Errorf("delete calendar event %q: %w", opts.EventID, err)
	}
	return nil
}

func (c *Client) FreeBusy(ctx context.Context, opts FreeBusyOptions) (*calendar.FreeBusyResponse, error) {
	if opts.TimeMin == "" {
		return nil, fmt.Errorf("time min is required")
	}
	if opts.TimeMax == "" {
		return nil, fmt.Errorf("time max is required")
	}
	if opts.TimeZone == "" {
		opts.TimeZone = "Asia/Jerusalem"
	}
	if len(opts.CalendarIDs) == 0 {
		opts.CalendarIDs = []string{"primary"}
	}

	items := make([]*calendar.FreeBusyRequestItem, 0, len(opts.CalendarIDs))
	for _, id := range opts.CalendarIDs {
		id = strings.TrimSpace(id)
		if id != "" {
			items = append(items, &calendar.FreeBusyRequestItem{Id: id})
		}
	}
	req := &calendar.FreeBusyRequest{
		TimeMin:  opts.TimeMin,
		TimeMax:  opts.TimeMax,
		TimeZone: opts.TimeZone,
		Items:    items,
	}
	resp, err := c.service.Freebusy.Query(req).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("query freebusy: %w", err)
	}
	return resp, nil
}

func SupportedEventUpdateFields() []string {
	fields := make([]string, 0, len(eventUpdateFieldSet))
	for field := range eventUpdateFieldSet {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	return fields
}

func ParseEventFieldUpdate(raw string) (EventFieldUpdate, error) {
	field, value, ok := strings.Cut(strings.TrimSpace(raw), "=")
	if !ok {
		return EventFieldUpdate{}, fmt.Errorf("field update %q must use name=value", raw)
	}
	field = strings.TrimSpace(field)
	value = strings.TrimSpace(value)
	if field == "" || value == "" {
		return EventFieldUpdate{}, fmt.Errorf("field update %q must include a non-empty name and value", raw)
	}
	if _, ok := eventUpdateFieldSet[field]; !ok {
		return EventFieldUpdate{}, fmt.Errorf("unsupported update field %q; supported fields: %s", field, strings.Join(SupportedEventUpdateFields(), ","))
	}
	return EventFieldUpdate{Field: field, Value: value}, nil
}

func WriteJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

var eventUpdateFieldSet = map[string]struct{}{
	"attendee":        {},
	"description":     {},
	"remove-attendee": {},
	"end":             {},
	"location":        {},
	"start":           {},
	"summary":         {},
}

// DateLayout is the layout of an all-day event's date.
const DateLayout = "2006-01-02"

// IsDate reports whether value is a bare calendar date (YYYY-MM-DD).
func IsDate(value string) bool {
	_, err := time.Parse(DateLayout, strings.TrimSpace(value))
	return err == nil
}

// AllDayRange validates an all-day range. end is exclusive; an empty end
// means the single day start.
func AllDayRange(start, end string) (string, string, error) {
	start = strings.TrimSpace(start)
	end = strings.TrimSpace(end)
	startDay, err := time.Parse(DateLayout, start)
	if err != nil {
		return "", "", fmt.Errorf("all-day start %q must be YYYY-MM-DD", start)
	}
	if end == "" {
		return start, startDay.AddDate(0, 0, 1).Format(DateLayout), nil
	}
	endDay, err := time.Parse(DateLayout, end)
	if err != nil {
		return "", "", fmt.Errorf("all-day end %q must be YYYY-MM-DD", end)
	}
	if !endDay.After(startDay) {
		return "", "", fmt.Errorf("all-day end %s must be after start %s (end is exclusive: a one-day event on %s ends on %s)", end, start, start, startDay.AddDate(0, 0, 1).Format(DateLayout))
	}
	return start, end, nil
}

// ApplyEventFieldUpdates applies field updates to a fetched event and
// prepares it to be sent back with Events.Update.
func ApplyEventFieldUpdates(event *calendar.Event, fields []EventFieldUpdate, timezone string) error {
	for _, field := range fields {
		if err := applyEventFieldUpdate(event, field, timezone); err != nil {
			return err
		}
	}
	if event.Start != nil && event.End != nil {
		startAllDay := event.Start.Date != ""
		endAllDay := event.End.Date != ""
		if startAllDay != endAllDay {
			return fmt.Errorf("start and end must both be dates (YYYY-MM-DD, all-day) or both be times; update both start and end together")
		}
		if startAllDay && event.End.Date <= event.Start.Date {
			return fmt.Errorf("all-day end %s must be after start %s (end is exclusive)", event.End.Date, event.Start.Date)
		}
	}
	normalizeReminders(event)
	return nil
}

// normalizeReminders makes reminders survive a full Events.Update. Go drops
// useDefault=false from the JSON, the API then assumes useDefault=true, and
// rejects the request because overrides are also set.
func normalizeReminders(event *calendar.Event) {
	if event.Reminders == nil {
		return
	}
	if len(event.Reminders.Overrides) > 0 {
		event.Reminders.UseDefault = false
	}
	event.Reminders.ForceSendFields = appendUnique(event.Reminders.ForceSendFields, "UseDefault")
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func applyEventFieldUpdate(event *calendar.Event, field EventFieldUpdate, timezone string) error {
	switch field.Field {
	case "summary":
		event.Summary = field.Value
	case "description":
		event.Description = field.Value
	case "location":
		event.Location = field.Value
	case "start":
		event.Start = eventDateTime(field.Value, timezone)
	case "end":
		event.End = eventDateTime(field.Value, timezone)
	case "attendee":
		if !hasAttendee(event.Attendees, field.Value) {
			event.Attendees = append(event.Attendees, &calendar.EventAttendee{Email: field.Value})
		}
	case "remove-attendee":
		if !hasAttendee(event.Attendees, field.Value) {
			return fmt.Errorf("%s is not a guest of this event", field.Value)
		}
		kept := make([]*calendar.EventAttendee, 0, len(event.Attendees))
		for _, attendee := range event.Attendees {
			if attendee == nil || !strings.EqualFold(strings.TrimSpace(attendee.Email), strings.TrimSpace(field.Value)) {
				kept = append(kept, attendee)
			}
		}
		event.Attendees = kept
		if len(kept) == 0 {
			event.ForceSendFields = appendUnique(event.ForceSendFields, "Attendees")
		}
	default:
		return fmt.Errorf("unsupported update field %q; supported fields: %s", field.Field, strings.Join(SupportedEventUpdateFields(), ","))
	}
	return nil
}

// eventDateTime makes an all-day date for a bare YYYY-MM-DD value and a
// timed value otherwise.
func eventDateTime(value, timezone string) *calendar.EventDateTime {
	if IsDate(value) {
		return &calendar.EventDateTime{Date: strings.TrimSpace(value)}
	}
	return &calendar.EventDateTime{DateTime: value, TimeZone: timezone}
}

func hasAttendee(attendees []*calendar.EventAttendee, email string) bool {
	for _, attendee := range attendees {
		if attendee != nil && strings.EqualFold(strings.TrimSpace(attendee.Email), strings.TrimSpace(email)) {
			return true
		}
	}
	return false
}

func eventMatchesAttendees(event *calendar.Event, attendees []string) bool {
	if len(attendees) == 0 {
		return true
	}
	wanted := make(map[string]struct{}, len(attendees))
	for _, attendee := range attendees {
		attendee = strings.ToLower(strings.TrimSpace(attendee))
		if attendee != "" {
			wanted[attendee] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return true
	}
	for _, attendee := range event.Attendees {
		if attendee == nil {
			continue
		}
		if _, ok := wanted[strings.ToLower(strings.TrimSpace(attendee.Email))]; ok {
			return true
		}
	}
	return false
}

type RespondEventOptions struct {
	CalendarID string
	// EventID or ICalUID names the event; ICalUID is the UID line of an
	// invitation's .ics, for invitations that carry no Calendar link.
	EventID     string
	ICalUID     string
	Response    string
	SendUpdates string
}

// ValidResponses are the attendee answers Google Calendar accepts.
var ValidResponses = []string{"accepted", "declined", "tentative"}

// RespondToEvent answers an invitation as the calendar's owner: it sets the
// owner's own attendee responseStatus, and by default Google tells the organizer.
func (c *Client) RespondToEvent(ctx context.Context, opts RespondEventOptions) (*calendar.Event, error) {
	if opts.CalendarID == "" {
		opts.CalendarID = "primary"
	}
	if opts.SendUpdates == "" {
		opts.SendUpdates = "all"
	}
	valid := false
	for _, r := range ValidResponses {
		valid = valid || opts.Response == r
	}
	if !valid {
		return nil, fmt.Errorf("response must be one of %s", strings.Join(ValidResponses, ", "))
	}
	eventID := opts.EventID
	if eventID == "" {
		if opts.ICalUID == "" {
			return nil, fmt.Errorf("an event ID or an iCalendar UID is required")
		}
		found, err := c.service.Events.List(opts.CalendarID).ICalUID(opts.ICalUID).Context(ctx).Do()
		if err != nil {
			return nil, fmt.Errorf("find calendar event with UID %q: %w", opts.ICalUID, err)
		}
		if len(found.Items) == 0 {
			return nil, fmt.Errorf("no event with UID %q on calendar %q", opts.ICalUID, opts.CalendarID)
		}
		eventID = found.Items[0].Id
	}
	event, err := c.GetEvent(ctx, GetEventOptions{CalendarID: opts.CalendarID, EventID: eventID})
	if err != nil {
		return nil, err
	}
	if err := SetOwnResponse(event, opts.Response); err != nil {
		return nil, err
	}
	patch := &calendar.Event{Attendees: event.Attendees}
	updated, err := c.service.Events.Patch(opts.CalendarID, eventID, patch).
		SendUpdates(opts.SendUpdates).
		Context(ctx).
		Do()
	if err != nil {
		return nil, fmt.Errorf("respond to calendar event %q: %w", eventID, err)
	}
	return updated, nil
}

// SetOwnResponse marks the calendar owner's attendee entry (Self) with response.
func SetOwnResponse(event *calendar.Event, response string) error {
	for _, attendee := range event.Attendees {
		if attendee.Self {
			attendee.ResponseStatus = response
			return nil
		}
	}
	return fmt.Errorf("event %q has no attendee entry for this calendar's owner: it is not an invitation", event.Id)
}
