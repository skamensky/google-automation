package googlechat

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gmail "google.golang.org/api/gmail/v1"
)

const transcript = `<conversation xmlns="google:archive:conversation" xmlns:t="google:timestamp">
<message xmlns="jabber:client" from="a@x/device" to="b@x"><body>hey &amp; שלום</body><t:time ms="1234"/></message>
<message xmlns="jabber:client"><gap xmlns="google:archive:conversation"/></message>
<message xmlns="jabber:client" from="b@x" to="a@x"><body>yes</body><t:time ms="1234"/></message>
</conversation>`

func TestConversation(t *testing.T) {
	part := &gmail.MessagePart{MimeType: "text/xml", Body: &gmail.MessagePartBody{AttachmentId: "abc"}}
	m := &gmail.Message{Id: "abc", Payload: &gmail.MessagePart{Parts: []*gmail.MessagePart{part}}}
	if r, e := Parse(m, nil); e != nil || len(r) != 0 {
		t.Fatal("ordinary XML mail treated as chat")
	}
	m.LabelIds = []string{"INBOX", "CHAT"}
	if _, e := Parse(m, nil); e == nil {
		t.Fatal("missing attachment accepted")
	}
	data := base64.URLEncoding.EncodeToString([]byte(transcript))
	rows, e := Parse(m, func(id string) (string, error) { return data, nil })
	if e != nil || len(rows) != 2 || rows[0].Body != "hey & שלום" || rows[0].Sender != "a@x/device" || rows[1].Position != 3 || rows[1].SentAt.UnixMilli() != 1234 {
		t.Fatalf("conversation: %v %v", rows, e)
	}
	part.Body.Data = base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(transcript, "1234", "bad", 1)))
	if _, e := Parse(m, nil); e == nil {
		t.Fatal("bad timestamp accepted")
	}
	part.Body.Data = data
	dir := t.TempDir()
	write := func(name string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("inventory.json", map[string]any{"complete": true, "messages": []gmail.Message{{Id: m.Id}}})
	if _, e := ReadArchive(dir, "a@x"); e == nil {
		t.Fatal("missing message accepted")
	}
	write("abc.json", m)
	out, e := ReadArchive(dir, "a@x")
	if e != nil || len(out) != 2 || out[1].Position != 3 || out[0].GmailID != "abc" || out[0].Account != "a@x" {
		t.Fatal(out, e)
	}
	for _, asJSON := range []bool{true, false} {
		path := filepath.Join(dir, "export")
		if err := Write(path, out, asJSON); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if asJSON && !json.Valid(raw) || !asJSON && !strings.Contains(string(raw), time.UnixMilli(1234).UTC().Format(time.RFC3339Nano)) {
			t.Fatal("invalid export")
		}
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
			t.Fatal("export permissions")
		}
	}
}
