package googlecache

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/html/charset"
	gmail "google.golang.org/api/gmail/v1"
	people "google.golang.org/api/people/v1"
)

func b64(s string) string { return base64.URLEncoding.EncodeToString([]byte(s)) }

func header(pairs ...string) (out []*gmail.MessagePartHeader) {
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, &gmail.MessagePartHeader{Name: pairs[i], Value: pairs[i+1]})
	}
	return
}

func text(kind, body string, headers ...string) *gmail.MessagePart {
	return &gmail.MessagePart{MimeType: kind, Headers: header(headers...), Body: &gmail.MessagePartBody{Data: b64(body), Size: int64(len(body))}}
}

func TestMessage(t *testing.T) {
	e, _ := charset.Lookup("windows-1255")
	old, _ := e.NewEncoder().String("שלום לדוגמה")
	m := &gmail.Message{Id: "a", InternalDate: 1700000000000, Snippet: "Tom &amp; co", Payload: &gmail.MessagePart{
		MimeType: "multipart/mixed",
		Headers: header("Subject", "=?UTF-8?B?15fXqdeR15XXnw==?=", "FROM", `Example, Person <Person@Example.invalid>`, "To", "a@example.invalid, broken <b@example.invalid",
			"Message-Id", "<1@x>", "References", "<2@x>\r\n <3@x>", "Date", "not a date", "Received", "one", "Received", "two"),
		Parts: []*gmail.MessagePart{
			{MimeType: "multipart/alternative", Parts: []*gmail.MessagePart{
				text("text/plain", old, "Content-Type", `text/plain; charset="windows-1255"`),
				{MimeType: "text/html", Body: &gmail.MessagePartBody{AttachmentId: "large"}},
			}},
			{PartId: "1", MimeType: "image/png", Filename: "logo.png", Headers: header("Content-Disposition", "inline", "Content-ID", "<cid>"), Body: &gmail.MessagePartBody{AttachmentId: "x", Size: 5}},
			{PartId: "2", MimeType: "message/rfc822", Filename: "forward.eml", Parts: []*gmail.MessagePart{
				text("text/plain", "not my body"), {PartId: "2.1", MimeType: "application/pdf", Filename: "דוח.pdf", Body: &gmail.MessagePartBody{AttachmentId: "y"}}}},
		}}}
	r, err := newMessage(m, func(id string) (string, error) { return b64("<style>no</style><p>Hi&nbsp;there</p>"), nil })
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ got, want any }{
		{r.Subject, "חשבון"}, {r.Text, "שלום לדוגמה"}, {r.TextFromHTML, false}, {r.HTML, "<style>no</style><p>Hi&nbsp;there</p>"},
		{r.FromAddress, "person@example.invalid"}, {r.FromName, "Example, Person"}, {r.To, []string{"a@example.invalid", "b@example.invalid"}},
		{r.References, []string{"<2@x>", "<3@x>"}}, {r.SentAt, (*time.Time)(nil)}, {r.Headers["received"], []string{"one", "two"}},
		{r.AttachmentNames, "logo.png\nforward.eml\nדוח.pdf"}, {r.Attachments[0].Inline, true}, {r.Attachments[0].ContentID, "cid"},
		{len(r.Attachments), 3}, {r.Snippet, "Tom & co"},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("got %#v, want %#v", c.got, c.want)
		}
	}
	m.Payload = text("text/html", "<title>x</title><div>First</div><table><tr><td>a</td><td>b</td></tr></table><script>no()</script>")
	if r, _ = newMessage(m, nil); r.Text != "First\na b" || !r.TextFromHTML {
		t.Errorf("text of HTML: %q", r.Text)
	}
	m.Payload = nil
	if _, err := newMessage(m, nil); err != nil {
		t.Error(err)
	}
}

func TestEncode(t *testing.T) {
	in := "a\x00b\\u0000<c>\xff"
	data, err := encode(in)
	var out string
	if err != nil || json.Unmarshal(data, &out) != nil || out != "ab\\u0000<c>\uFFFD" || strings.Contains(string(data), "u003c") {
		t.Fatalf("%s %q %v", data, out, err)
	}
}

func TestContact(t *testing.T) {
	c := newContact(&people.Person{ResourceName: "people/1", Names: []*people.Name{{DisplayName: "דוגמה"}},
		EmailAddresses: []*people.EmailAddress{{Value: "X@Example.invalid"}}, PhoneNumbers: []*people.PhoneNumber{{Value: "050", CanonicalForm: "+97250"}},
		Addresses: []*people.Address{{City: "Haifa", FormattedValue: "Street 1, Haifa"}}, Birthdays: []*people.Birthday{{Date: &people.Date{Month: 2, Day: 29}}}})
	if c.Name != "דוגמה" || c.Emails[0] != "x@example.invalid" || c.Phones[0] != "+97250" || c.Cities[0] != "Haifa" || *c.Birthday != "--02-29" {
		t.Fatalf("%+v", c)
	}
}

// world is a mailbox and a cloud that keeps what it is sent.
type world struct {
	sync.Mutex
	mailbox map[string][]string // id -> labels
	history string              // the answer to history.list; empty means too old
	poison  string              // an id the database refuses
	held    string              // an id Gmail lists and does not hand over
	busy    int                 // answers that are 429 first
	stored  map[string][]string
	done    map[string]any
	calls   int
}

func (w *world) serve(rw http.ResponseWriter, r *http.Request) {
	w.Lock()
	defer w.Unlock()
	answer := func(v any) { json.NewEncoder(rw).Encode(v) }
	path := r.URL.Path
	if !strings.HasPrefix(path, "/rest/") {
		w.calls++
		if r.Method != http.MethodGet {
			panic("the sync may only read from Google: " + r.Method + path)
		}
		if w.busy > 0 {
			w.busy--
			http.Error(rw, `{"error":{"code":429}}`, 429)
			return
		}
	}
	id := path[strings.LastIndex(path, "/")+1:]
	switch {
	case strings.HasSuffix(path, "/profile"):
		answer(map[string]any{"emailAddress": "Me@example.invalid", "historyId": "900"})
	case strings.HasSuffix(path, "/labels"):
		var list []any
		for _, l := range []string{"INBOX", "SENT", "STARRED"} {
			list = append(list, map[string]any{"id": l, "name": l, "type": "system"})
		}
		answer(map[string]any{"labels": list})
	case strings.HasSuffix(path, "/history"):
		if w.history == "" {
			http.Error(rw, `{"error":{"code":404}}`, 404)
			return
		}
		io.WriteString(rw, w.history)
	case strings.HasSuffix(path, "/messages"):
		var list []any
		for id, labels := range w.mailbox {
			if l := r.URL.Query().Get("labelIds"); l == "" || slices.Contains(labels, l) {
				list = append(list, map[string]any{"id": id})
			}
		}
		answer(map[string]any{"messages": list})
	case strings.Contains(path, "/messages/"):
		labels, ok := w.mailbox[id]
		if !ok {
			http.Error(rw, `{"error":{"code":404}}`, 404)
			return
		}
		if id == w.held {
			http.Error(rw, `{"error":{"code":400,"message":"Precondition check failed.","errors":[{"reason":"failedPrecondition","message":"Precondition check failed."}]}}`, 400)
			return
		}
		answer(map[string]any{"id": id, "labelIds": labels, "internalDate": "1700000000000", "payload": map[string]any{"mimeType": "text/plain"}})
	case strings.HasPrefix(path, "/rest/"):
		var in struct {
			Messages []message           `json:"p_messages"`
			Listing  map[string][]string `json:"p_listing"`
			Changes  struct {
				Labels  map[string][]string `json:"labels"`
				Deleted []string            `json:"deleted"`
			} `json:"p_changes"`
		}
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &in)
		switch id {
		case "gmail_store":
			for _, m := range in.Messages {
				if m.ID == w.poison {
					http.Error(rw, `{"code":"22P02","message":"bad","details":"private"}`, 400)
					return
				}
			}
			for _, m := range in.Messages {
				w.stored[m.ID] = m.Labels
			}
			answer(len(in.Messages))
		case "gmail_compare":
			diff := map[string][]string{}
			for id, labels := range in.Listing {
				if have, ok := w.stored[id]; !ok {
					diff["missing"] = append(diff["missing"], id)
				} else if !slices.Equal(have, labels) {
					diff["relabelled"] = append(diff["relabelled"], id)
				}
			}
			for id := range w.stored {
				if _, ok := in.Listing[id]; !ok {
					diff["extra"] = append(diff["extra"], id)
				}
			}
			answer(diff)
		case "gmail_change":
			for id, l := range in.Changes.Labels {
				w.stored[id] = l
			}
			for _, id := range in.Changes.Deleted {
				delete(w.stored, id)
			}
		case "sync_done":
			json.Unmarshal(body, &w.done)
		}
	default:
		panic(path)
	}
}

func TestSyncGmail(t *testing.T) {
	firstWait = time.Millisecond
	w := &world{mailbox: map[string][]string{}, stored: map[string][]string{}, busy: 3}
	for i := range 450 {
		w.mailbox[fmt.Sprint("m", i)] = []string{"INBOX"}
	}
	server := httptest.NewServer(http.HandlerFunc(w.serve))
	defer server.Close()
	g, _ := gmail.New(server.Client())
	g.BasePath = server.URL + "/"
	s := &syncer{Options: Options{Account: "me@example.invalid", Log: t.Logf}, cloud: newCloud(Key{server.URL, "x"}), gmail: g.Users}
	now := time.Now()
	sync := func(from state) (counts, error) { return s.run(context.Background(), "gmail", from, s.syncGmail) }
	same := func(what string) {
		t.Helper()
		if !reflect.DeepEqual(w.mailbox, w.stored) {
			t.Fatalf("%s: the copy differs: %d and %d messages", what, len(w.mailbox), len(w.stored))
		}
	}

	w.poison = "m7"
	if n, err := sync(state{}); err == nil || n.Stored != 449 || w.done["p_cursor"] != nil || strings.Contains(fmt.Sprint(w.done["p_error"]), "private") {
		t.Fatalf("a refused message: %+v %v %v", n, err, w.done)
	}
	w.poison = ""
	if n, err := sync(state{}); err != nil || n.Stored != 1 || w.done["p_cursor"] != "900" {
		t.Fatalf("going on: %+v %v %v", n, err, w.done)
	}
	same("first download")

	w.mailbox["new"], w.mailbox["m1"] = []string{"SENT"}, []string{"INBOX", "STARRED"}
	delete(w.mailbox, "m2")
	w.history = `{"historyId":"950","history":[{"messagesAdded":[{"message":{"id":"new"}},{"message":{"id":"brief"}}]},
		{"labelsAdded":[{"message":{"id":"m1"}},{"message":{"id":"new"}}]},{"messagesDeleted":[{"message":{"id":"m2"}},{"message":{"id":"brief"}}]}]}`
	if n, err := sync(state{"900", &now}); err != nil || n != (counts{Stored: 1, Relabelled: 1, Deleted: 2}) || w.done["p_cursor"] != "950" {
		t.Fatalf("history: %+v %v %v", n, err, w.done)
	}
	same("history")

	w.history, w.calls = `{"historyId":"951"}`, 0
	if n, err := sync(state{"950", &now}); err != nil || n.changed() || w.calls != 3 {
		t.Fatalf("nothing new: %+v %v, %d calls", n, err, w.calls)
	}

	w.history = ""
	delete(w.mailbox, "m3")
	w.mailbox["m4"] = []string{}
	if n, err := sync(state{"5", &now}); err != nil || !n.Full || n.Deleted != 1 || n.Relabelled != 1 || w.done["p_cursor"] != "900" {
		t.Fatalf("old history: %+v %v", n, err)
	}
	same("old history")

	w.held, w.mailbox["held"] = "held", []string{"INBOX"}
	w.mailbox["after"] = []string{"INBOX"}
	if n, err := sync(state{}); err != nil || n.Stored != 1 || s.withheld.Load() != 1 || w.done["p_cursor"] != "900" {
		t.Fatalf("a withheld message: %+v %v, %d", n, err, s.withheld.Load())
	}
	w.held = ""
	if n, err := sync(state{}); err != nil || n.Stored != 1 {
		t.Fatalf("handed over later: %+v %v", n, err)
	}
	same("withheld")

	s.Account = "other@example.invalid"
	if _, err := sync(state{}); err == nil {
		t.Fatal("synced another account")
	}
}

func TestChatSyncRecord(t *testing.T) {
	const xmlBody = `<conversation xmlns="google:archive:conversation">
  <message xmlns="jabber:client" from="a" to="b"><body>test</body><time xmlns="google:timestamp" ms="9001"/></message>
 </conversation>`
	m := &gmail.Message{Id: "example", LabelIds: []string{"CHAT"}, Payload: &gmail.MessagePart{
		Parts: []*gmail.MessagePart{
			{MimeType: "text/xml", Body: &gmail.MessagePartBody{Data: b64(xmlBody)}},
			{MimeType: "text/html", Body: &gmail.MessagePartBody{Data: b64("<p>Transcript</p>")}},
		},
	}}
	r, err := newMessage(m, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := encode(r)
	if err != nil || !strings.Contains(string(raw), `"chats":[{"position":1,`) || r.Text != "Transcript" || len(r.Chats) != 1 || r.Chats[0].Body != "test" {
		t.Fatalf("missing transcript or individual message: %v", err)
	}
}
