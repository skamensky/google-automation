// Package googlechat reads legacy Google Talk conversations archived by Gmail.
package googlechat

import (
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	gmail "google.golang.org/api/gmail/v1"
)

type Message struct {
	Position  int       `json:"position"`
	SentAt    time.Time `json:"sent_at"`
	Sender    string    `json:"sender"`
	Recipient string    `json:"recipient"`
	Body      string    `json:"body"`
}

// Parse ignores regular mail, including XML attachments sent by mail.
func Parse(m *gmail.Message, fetch func(string) (string, error)) ([]Message, error) {
	if !slices.Contains(m.LabelIds, "CHAT") {
		return nil, nil
	}
	if m.Payload == nil {
		return nil, errors.New("missing chat payload")
	}
	for _, p := range append([]*gmail.MessagePart{m.Payload}, m.Payload.Parts...) {
		if p.MimeType != "text/xml" || p.Body == nil || p.Filename != "" {
			continue
		}
		data := p.Body.Data
		if data == "" && p.Body.AttachmentId != "" {
			if fetch == nil {
				return nil, errors.New("chat XML stored externally; download the full part")
			}
			var err error
			data, err = fetch(p.Body.AttachmentId)
			if err != nil {
				return nil, err
			}
		}
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(data, "="))
		if err != nil {
			return nil, errors.New("invalid chat encoding")
		}
		return parseXML(raw)
	}
	return nil, errors.New("missing Google Talk XML")
}

func parseXML(data []byte) ([]Message, error) {
	var convo struct {
		XMLName  xml.Name `xml:"google:archive:conversation conversation"`
		Messages []struct {
			From string    `xml:"from,attr"`
			To   string    `xml:"to,attr"`
			Body *string   `xml:"body"`
			Gap  *struct{} `xml:"gap"`
			Time struct {
				MS *int64 `xml:"ms,attr"`
			} `xml:"google:timestamp time"`
		} `xml:"jabber:client message"`
	}
	if err := xml.Unmarshal(data, &convo); err != nil {
		return nil, errors.New("invalid Google Talk conversation XML")
	}
	if len(convo.Messages) == 0 {
		return nil, errors.New("missing Google Talk messages")
	}
	var rows []Message
	for i, m := range convo.Messages {
		if m.Body == nil && m.Gap != nil {
			continue
		}
		if m.Body == nil || m.Time.MS == nil || m.From == "" || m.To == "" {
			return nil, fmt.Errorf("incomplete chat message at position %d", i+1)
		}
		rows = append(rows, Message{Position: i + 1, SentAt: time.UnixMilli(*m.Time.MS).UTC(), Sender: m.From, Recipient: m.To, Body: *m.Body})
	}
	return rows, nil
}
