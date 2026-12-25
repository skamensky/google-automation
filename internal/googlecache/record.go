package googlecache

import (
	"encoding/base64"
	"mime"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/skamensky/google-automation/internal/googlechat"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/net/html/charset"
	gmail "google.golang.org/api/gmail/v1"
	people "google.golang.org/api/people/v1"
)

// The fields are the columns of postgres/cache.sql.
type message struct {
	ID              string              `json:"id"`
	ThreadID        string              `json:"thread_id"`
	HistoryID       uint64              `json:"history_id"`
	MessageID       *string             `json:"message_id"`
	InReplyTo       *string             `json:"in_reply_to"`
	References      []string            `json:"references_ids"`
	Subject         string              `json:"subject"`
	Sender          string              `json:"sender"`
	FromAddress     string              `json:"from_address"`
	FromName        string              `json:"from_name"`
	Recipients      string              `json:"recipients"`
	To              []string            `json:"to_addresses"`
	Cc              []string            `json:"cc_addresses"`
	Bcc             []string            `json:"bcc_addresses"`
	SentAt          *time.Time          `json:"sent_at"`
	ReceivedAt      time.Time           `json:"received_at"`
	Labels          []string            `json:"label_ids"`
	Snippet         string              `json:"snippet"`
	Size            int64               `json:"size"`
	Text            string              `json:"body_text"`
	TextFromHTML    bool                `json:"body_from_html"`
	HTML            string              `json:"body_html"`
	Headers         map[string][]string `json:"headers"`
	AttachmentNames string              `json:"attachment_names"`
	Attachments     []attachment        `json:"attachments"`

	Chats []googlechat.Message `json:"chats,omitempty"`
}

type attachment struct {
	PartID       string `json:"part_id"`
	Name         string `json:"name"`
	MimeType     string `json:"mime_type"`
	Size         int64  `json:"size"`
	Inline       bool   `json:"inline"`
	ContentID    string `json:"content_id,omitempty"`
	AttachmentID string `json:"attachment_id,omitempty"`
}

// longest keeps one message far below what one request may hold.
const longest = 8 << 20

// newMessage turns a message in Gmail's full format into a record. fetch gets the text of a part that
// Gmail sends apart because of its size.
func newMessage(m *gmail.Message, fetch func(attachmentID string) (string, error)) (*message, error) {
	out := &message{ID: m.Id, ThreadID: m.ThreadId, HistoryID: m.HistoryId, ReceivedAt: time.UnixMilli(m.InternalDate).UTC(),
		Labels: some(m.LabelIds), Snippet: html.UnescapeString(m.Snippet), Size: m.SizeEstimate, Headers: map[string][]string{},
		References: []string{}, To: []string{}, Cc: []string{}, Bcc: []string{}, Attachments: []attachment{}}
	chats, err := googlechat.Parse(m, fetch)
	if err != nil {
		return nil, err
	}
	out.Chats = chats
	if m.Payload == nil {
		return out, nil
	}
	for _, h := range m.Payload.Headers {
		name := strings.ToLower(h.Name)
		out.Headers[name] = append(out.Headers[name], decodeHeader(h.Value))
	}
	first := func(name string) string {
		if v := out.Headers[name]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	optional := func(name string) *string {
		if v := strings.TrimSpace(first(name)); v != "" {
			return &v
		}
		return nil
	}
	out.MessageID, out.InReplyTo = optional("message-id"), optional("in-reply-to")
	out.References = append(out.References, strings.Fields(first("references"))...)
	out.Subject, out.Sender = first("subject"), first("from")
	if from := addresses(out.Sender); len(from) > 0 {
		out.FromAddress = from[0]
	}
	out.FromName = senderName(out.Sender)
	var recipients []string
	for name, list := range map[string]*[]string{"to": &out.To, "cc": &out.Cc, "bcc": &out.Bcc} {
		*list = append(*list, addresses(strings.Join(out.Headers[name], ", "))...)
	}
	for _, name := range []string{"to", "cc", "bcc"} {
		recipients = append(recipients, out.Headers[name]...)
	}
	out.Recipients = strings.Join(recipients, ", ")
	if t, err := mail.ParseDate(first("date")); err == nil && t.Year() > 1900 && t.Year() < 2200 {
		t = t.UTC()
		out.SentAt = &t
	}

	var plain, rich, names []string
	var walk func(p *gmail.MessagePart, enclosed bool) error
	walk = func(p *gmail.MessagePart, enclosed bool) error {
		h := map[string]string{}
		for _, x := range p.Headers {
			h[strings.ToLower(x.Name)] = x.Value
		}
		kind := strings.ToLower(p.MimeType)
		disposition := strings.ToLower(strings.TrimSpace(h["content-disposition"]))
		if len(p.Parts) == 0 && p.Body != nil && p.Filename == "" && !strings.HasPrefix(disposition, "attachment") &&
			(kind == "text/plain" || kind == "text/html" || kind == "") {
			if enclosed { // the text of an attached message belongs to that attachment
				return nil
			}
			data := p.Body.Data
			if data == "" && p.Body.AttachmentId != "" {
				var err error
				if data, err = fetch(p.Body.AttachmentId); err != nil {
					return err
				}
			}
			text := decodeText(data, h["content-type"])
			if kind == "text/html" {
				rich = append(rich, text)
			} else {
				plain = append(plain, text)
			}
			return nil
		}
		if len(p.Parts) == 0 || kind == "message/rfc822" || p.Filename != "" {
			a := attachment{PartID: p.PartId, Name: decodeHeader(p.Filename), MimeType: kind,
				Inline: strings.HasPrefix(disposition, "inline"), ContentID: strings.Trim(h["content-id"], "<> ")}
			if p.Body != nil {
				a.Size, a.AttachmentID = p.Body.Size, p.Body.AttachmentId
			}
			if a.Name != "" || a.Size > 0 {
				out.Attachments = append(out.Attachments, a)
			}
			if a.Name != "" {
				names = append(names, a.Name)
			}
		}
		for _, child := range p.Parts {
			if err := walk(child, enclosed || kind == "message/rfc822"); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(m.Payload, false); err != nil {
		return nil, err
	}
	out.AttachmentNames = strings.Join(names, "\n")
	out.Text, out.HTML = shorten(strings.Join(plain, "\n")), shorten(strings.Join(rich, "\n"))
	if out.HTML != "" {
		// Many newsletters carry a plain part that only says to open the web page.
		if words := htmlText(out.HTML); len(strings.TrimSpace(out.Text))*4 < len(words) {
			out.Text = shorten(strings.TrimSpace(out.Text + "\n" + words))
			out.TextFromHTML = true
		}
	}
	return out, nil
}

func some(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

func shorten(s string) string {
	if len(s) <= longest {
		return s
	}
	return strings.ToValidUTF8(s[:longest], "")
}

var words = mime.WordDecoder{CharsetReader: charset.NewReaderLabel}

func decodeHeader(s string) string {
	if strings.Contains(s, "=?") {
		if d, err := words.DecodeHeader(s); err == nil {
			s = d
		}
	}
	return decodeBytes([]byte(s), "")
}

// decodeText reads a body part. Gmail usually hands out UTF-8 whatever the part's own header says.
func decodeText(data, contentType string) string {
	raw, err := base64.URLEncoding.DecodeString(data)
	if err != nil {
		if raw, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(data, "=")); err != nil {
			return ""
		}
	}
	_, params, _ := mime.ParseMediaType(contentType)
	return decodeBytes(raw, params["charset"])
}

func decodeBytes(raw []byte, label string) string {
	label = strings.ToLower(label)
	// ISO-2022 text looks like plain ASCII, so being valid UTF-8 says nothing about it.
	if utf8.Valid(raw) && !(strings.HasPrefix(label, "iso-2022") && strings.ContainsRune(string(raw), 0x1b)) {
		return string(raw)
	}
	if e, name := charset.Lookup(label); e != nil && name != "utf-8" {
		if d, err := e.NewDecoder().Bytes(raw); err == nil {
			return string(d)
		}
	}
	// Mostly UTF-8 with a broken character, or else old mail without a charset, which here is Hebrew.
	if bad := strings.Count(string([]rune(string(raw))), "�"); bad*20 < len(raw) {
		return strings.ToValidUTF8(string(raw), "�")
	}
	e, _ := charset.Lookup("windows-1255")
	d, _ := e.NewDecoder().Bytes(raw)
	return string(d)
}

var spaces = regexp.MustCompile(`[ \t\r\f\x{00a0}\x{200b}-\x{200d}\x{034f}\x{00ad}\x{feff}]+`)
var gaps = regexp.MustCompile(`\s*\n\s*`)

// htmlText returns the words a reader sees, a line for each block.
func htmlText(s string) string {
	var b strings.Builder
	z := html.NewTokenizer(strings.NewReader(s))
	hidden := atom.Atom(0)
	for {
		switch z.Next() {
		case html.ErrorToken:
			return strings.TrimSpace(gaps.ReplaceAllString(spaces.ReplaceAllString(b.String(), " "), "\n"))
		case html.TextToken:
			if hidden == 0 {
				b.Write(z.Text())
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			switch a := atom.Lookup(name); a {
			case atom.Style, atom.Script, atom.Title:
				hidden = a
			case atom.Br, atom.P, atom.Div, atom.Tr, atom.Li, atom.H1, atom.H2, atom.H3, atom.H4, atom.Table:
				b.WriteByte('\n')
			case atom.Td, atom.Th:
				b.WriteByte(' ')
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			if a := atom.Lookup(name); a == hidden {
				hidden = 0
			} else if a == atom.P || a == atom.Div || a == atom.Tr {
				b.WriteByte('\n')
			}
		}
	}
}

var addressLike = regexp.MustCompile(`[^\s<>,;:"'()\[\]]+@[^\s<>,;:"'()\[\]]+`)

// addresses finds the e-mail addresses in a header, also in one that breaks the rules.
func addresses(header string) []string {
	var out []string
	if list, err := mail.ParseAddressList(header); err == nil {
		for _, a := range list {
			out = append(out, strings.ToLower(a.Address))
		}
		return out
	}
	for _, a := range addressLike.FindAllString(header, -1) {
		out = append(out, strings.ToLower(a))
	}
	return out
}

func senderName(header string) string {
	if a, err := mail.ParseAddress(header); err == nil {
		return a.Name
	}
	name, _, _ := strings.Cut(header, "<")
	if strings.Contains(name, "@") {
		return ""
	}
	return strings.Trim(name, "\" \t")
}

type contact struct {
	ResourceName  string         `json:"resource_name"`
	Name          string         `json:"name"`
	Nicknames     []string       `json:"nicknames"`
	Emails        []string       `json:"emails"`
	Phones        []string       `json:"phones"`
	Organizations []string       `json:"organizations"`
	Addresses     []string       `json:"addresses"`
	Cities        []string       `json:"cities"`
	Notes         string         `json:"notes"`
	Birthday      *string        `json:"birthday"`
	Person        *people.Person `json:"person"`
	UpdatedAt     *string        `json:"updated_at"`
}

func newContact(p *people.Person) *contact {
	c := &contact{ResourceName: p.ResourceName, Person: p, Nicknames: []string{}, Emails: []string{}, Phones: []string{},
		Organizations: []string{}, Addresses: []string{}, Cities: []string{}}
	add := func(list *[]string, value string) {
		if value = strings.TrimSpace(value); value != "" {
			*list = append(*list, value)
		}
	}
	if len(p.Names) > 0 {
		c.Name = p.Names[0].DisplayName
	}
	for _, x := range p.Nicknames {
		add(&c.Nicknames, x.Value)
	}
	for _, x := range p.EmailAddresses {
		add(&c.Emails, strings.ToLower(x.Value))
	}
	for _, x := range p.PhoneNumbers {
		if x.CanonicalForm != "" {
			add(&c.Phones, x.CanonicalForm)
		} else {
			add(&c.Phones, x.Value)
		}
	}
	for _, x := range p.Organizations {
		add(&c.Organizations, strings.Trim(x.Title+", "+x.Name, ", "))
	}
	for _, x := range p.Addresses {
		add(&c.Addresses, x.FormattedValue)
		add(&c.Cities, x.City)
	}
	var notes []string
	for _, x := range p.Biographies {
		add(&notes, x.Value)
	}
	c.Notes = strings.Join(notes, "\n")
	for _, x := range p.Birthdays {
		if d := x.Date; d != nil && d.Month > 0 && d.Day > 0 {
			s := time.Date(max(int(d.Year), 4), time.Month(d.Month), int(d.Day), 0, 0, 0, 0, time.UTC).Format("2006-01-02")
			if d.Year == 0 {
				s = "-" + s[4:]
			}
			c.Birthday = &s
			break
		}
	}
	if p.Metadata != nil {
		for _, s := range p.Metadata.Sources {
			if s.Type == "CONTACT" && s.UpdateTime != "" {
				c.UpdatedAt = &s.UpdateTime
			}
		}
	}
	return c
}
