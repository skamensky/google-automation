package googlechat

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	gmail "google.golang.org/api/gmail/v1"
)

// Row keeps a link back to the original conversation even in a chronological export.
type Row struct {
	Account string `json:"account"`
	GmailID string `json:"gmail_id"`
	Message
}

// ReadArchive follows the inventory so a resumed Gmail export cannot mix in stale files.
func ReadArchive(dir, account string) ([]Row, error) {
	var inv struct {
		Complete bool `json:"complete"`
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "inventory.json"))
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &inv); err != nil || !inv.Complete {
		return nil, errors.New("invalid or incomplete Gmail inventory")
	}
	seen := map[string]bool{}
	rows := []Row{}
	for _, item := range inv.Messages {
		if item.ID == "" || !filepath.IsLocal(item.ID) || strings.Contains(item.ID, "/") || seen[item.ID] {
			return nil, errors.New("invalid or repeated Gmail ID")
		}
		seen[item.ID] = true
		raw, err := os.ReadFile(filepath.Join(dir, item.ID+".json"))
		if err != nil {
			return nil, err
		}
		var m gmail.Message
		if json.Unmarshal(raw, &m) != nil || m.Id != item.ID {
			return nil, fmt.Errorf("invalid Gmail file for %s", item.ID)
		}
		chats, err := Parse(&m, nil)
		if err != nil {
			return nil, fmt.Errorf("Gmail %s: %w", item.ID, err)
		}
		for _, msg := range chats {
			rows = append(rows, Row{account, item.ID, msg})
		}
	}
	slices.SortFunc(rows, func(a, b Row) int {
		if c := a.SentAt.Compare(b.SentAt); c != 0 {
			return c
		}
		if c := strings.Compare(a.GmailID, b.GmailID); c != 0 {
			return c
		}
		return a.Position - b.Position
	})
	return rows, nil
}

// Write creates a private file beside its destination, publishing only a complete export.
func Write(path string, rows []Row, asJSON bool) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".chat-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = render(f, rows, asJSON); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func render(w io.Writer, rows []Row, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(w).Encode(rows)
	}
	for _, r := range rows {
		if _, err := fmt.Fprintf(w, "[%s] %s → %s  [%s #%d]\n%s\n\n", r.SentAt.UTC().Format("2006-01-02T15:04:05.000Z"), r.Sender, r.Recipient, r.GmailID, r.Position, r.Body); err != nil {
			return err
		}
	}
	return nil
}
