package googlecache

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/skamensky/google-automation/internal/googlechat"
)

// Chats pages by the full sort key: timestamps can repeat even inside one conversation.
func Chats(ctx context.Context, account string) ([]googlechat.Row, error) {
	rows := []googlechat.Row{}
	cursor := []string{account, "-infinity", "", "0"}
	for {
		raw, err := Query(ctx, `select account,gmail_id,position,sent_at,sender,recipient,body
			from chat_messages where account=$1 and (sent_at,gmail_id,position)>($2::timestamptz,$3,$4::integer)
			order by sent_at,gmail_id,position`, cursor, 2000)
		if err != nil {
			return nil, err
		}
		var page struct {
			Rows      []googlechat.Row `json:"rows"`
			Truncated bool             `json:"truncated"`
		}
		if err = json.Unmarshal(raw, &page); err != nil {
			return nil, err
		}
		rows = append(rows, page.Rows...)
		if !page.Truncated {
			return rows, nil
		}
		if len(page.Rows) == 0 {
			return nil, errors.New("empty truncated chat page")
		}
		last := rows[len(rows)-1]
		cursor = []string{account, last.SentAt.Format(time.RFC3339Nano), last.GmailID, strconv.Itoa(last.Position)}
	}
}
