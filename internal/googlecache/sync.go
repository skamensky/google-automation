package googlecache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/oauth2"
	drive "google.golang.org/api/drive/v3"
	gmail "google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"
	people "google.golang.org/api/people/v1"

	"github.com/skamensky/google-automation/internal/googleauth"
)

const (
	workers = 10 // at 5 quota units a message this stays below Gmail's 250 a second
	// A batch is one transaction, so its size is what an interruption can cost.
	batchBytes    = 6 << 20
	batchMessages = 200
	// Every week the cache is compared with a complete listing, in case the history left something out.
	reconcileEvery = 7 * 24 * time.Hour
)

type Options struct {
	Account  string // must be the signed-in account
	Full     bool   // compare with a complete listing now
	LockFile string
	Auth     googleauth.Config
	Log      func(format string, args ...any)
}

// Result holds counts only, so that a log never holds mail.
type Result struct {
	Account string `json:"account"`
	Running bool   `json:"already_running,omitempty"`
	Gmail   counts `json:"gmail"`
	Contact counts `json:"contacts"`
	Drive   counts `json:"drive"`
	Seconds string `json:"seconds"`
}

type counts struct {
	Full       bool `json:"full,omitempty"`
	Stored     int  `json:"stored"`
	Relabelled int  `json:"relabelled,omitempty"`
	Deleted    int  `json:"deleted"`
	Withheld   int  `json:"withheld,omitempty"` // messages Gmail lists but would not hand over
}

func (c counts) changed() bool { return c.Stored+c.Relabelled+c.Deleted > 0 }

type state struct {
	Cursor       string     `json:"cursor"`
	ReconciledAt *time.Time `json:"reconciled_at"`
}

type syncer struct {
	Options
	cloud  *cloud
	gmail  *gmail.UsersService
	people *people.Service
	drive  *drive.Service

	withheld atomic.Int32
}

// Sync brings the cache up to date. The first run, or the next after an interrupted one, downloads
// everything that is missing. Runs never overlap on one machine.
func Sync(ctx context.Context, o Options) (*Result, error) {
	start := time.Now()
	o.Account = strings.ToLower(o.Account)
	out := &Result{Account: o.Account}
	if err := os.MkdirAll(filepath.Dir(o.LockFile), 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(o.LockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
		out.Running = true
		return out, nil
	} else if err != nil {
		return nil, err
	}

	key, err := loadKey(ctx, syncKey)
	if err != nil {
		return nil, err
	}
	// The timeout is what ends a connection that died while the laptop slept.
	o.Auth.Scopes = []string{gmail.GmailReadonlyScope, people.ContactsReadonlyScope, drive.DriveMetadataReadonlyScope}
	client, err := googleauth.NewClient(context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: time.Minute}), o.Auth)
	if err != nil {
		return nil, err
	}
	client.Timeout = 2 * time.Minute
	mail, err := gmail.New(client)
	if err != nil {
		return nil, err
	}
	s := &syncer{Options: o, cloud: newCloud(key), gmail: mail.Users}
	if s.people, err = people.New(client); err != nil {
		return nil, err
	}
	if s.drive, err = drive.New(client); err != nil {
		return nil, err
	}
	var states map[string]state
	if err := s.cloud.call(ctx, "sync_state", map[string]any{"p_account": o.Account}, &states); err != nil {
		return nil, err
	}
	// One source failing does not hold up the others.
	out.Gmail, err = s.run(ctx, "gmail", states["gmail"], s.syncGmail)
	out.Gmail.Withheld = int(s.withheld.Load())
	var contacts, files error
	out.Contact, contacts = s.run(ctx, "contacts", states["contacts"], s.syncContacts)
	out.Drive, files = s.run(ctx, "drive", states["drive"], s.syncDrive)
	out.Seconds = fmt.Sprintf("%.1f", time.Since(start).Seconds())
	return out, errors.Join(err, contacts, files)
}

func (s *syncer) run(ctx context.Context, source string, from state, fn func(context.Context, state) (counts, string, error)) (counts, error) {
	n, cursor, err := fn(ctx, from)
	done := map[string]any{"p_account": s.Account, "p_source": source, "p_cursor": cursor, "p_changed": n.changed(),
		"p_reconciled": n.Full, "p_error": nil}
	if err != nil {
		err = fmt.Errorf("%s: %w", source, err)
		if unreachable(err) { // says something about this machine's connection, not about the cache
			return n, err
		}
		done["p_cursor"], done["p_error"] = nil, fmt.Sprintf("%.500s", err.Error())
	}
	return n, errors.Join(err, s.cloud.call(ctx, "sync_done", done, nil))
}

// full tells whether to go through a complete listing instead of the changes since the cursor.
func (s *syncer) full(from state) bool {
	return s.Full || from.Cursor == "" || from.ReconciledAt == nil || time.Since(*from.ReconciledAt) > reconcileEvery
}

func (s *syncer) syncGmail(ctx context.Context, from state) (n counts, cursor string, err error) {
	// The history id is read before anything else, so whatever happens meanwhile comes with the next sync.
	var profile *gmail.Profile
	if err = retry(ctx, func() (err error) { profile, err = s.gmail.GetProfile("me").Context(ctx).Do(); return }); err != nil {
		return
	}
	if !strings.EqualFold(profile.EmailAddress, s.Account) {
		return n, "", errors.New("the signed-in Google account is not the one named by --account")
	}
	var labels *gmail.ListLabelsResponse
	if err = retry(ctx, func() (err error) { labels, err = s.gmail.Labels.List("me").Context(ctx).Do(); return }); err != nil {
		return
	}
	rows := []map[string]string{}
	for _, l := range labels.Labels {
		rows = append(rows, map[string]string{"id": l.Id, "name": l.Name, "type": l.Type})
	}
	if err = s.cloud.call(ctx, "gmail_store_labels", map[string]any{"p_account": s.Account, "p_labels": rows}, nil); err != nil {
		return
	}

	if !s.full(from) {
		n, cursor, err = s.gmailHistory(ctx, from.Cursor)
		var e *googleapi.Error
		if !errors.As(err, &e) || e.Code != http.StatusNotFound {
			return
		}
		s.Log("the history is too old to go on from")
	}
	n, err = s.gmailCompare(ctx, labels.Labels)
	n.Full = true
	return n, strconv.FormatUint(profile.HistoryId, 10), err
}

// gmailHistory applies what happened since the cursor.
func (s *syncer) gmailHistory(ctx context.Context, cursor string) (n counts, next string, err error) {
	since, err := strconv.ParseUint(cursor, 10, 64)
	if err != nil {
		return n, "", err
	}
	next = cursor
	const fetch, relabel, gone = 1, 2, 3
	todo := map[string]int{}
	for page := ""; ; {
		var h *gmail.ListHistoryResponse
		err = retry(ctx, func() (err error) {
			h, err = s.gmail.History.List("me").StartHistoryId(since).MaxResults(500).PageToken(page).Context(ctx).Do()
			return
		})
		if err != nil {
			return n, "", err
		}
		for _, r := range h.History {
			for _, x := range r.MessagesAdded {
				todo[x.Message.Id] = fetch
			}
			for _, x := range r.LabelsAdded {
				if todo[x.Message.Id] == 0 {
					todo[x.Message.Id] = relabel
				}
			}
			for _, x := range r.LabelsRemoved {
				if todo[x.Message.Id] == 0 {
					todo[x.Message.Id] = relabel
				}
			}
			for _, x := range r.MessagesDeleted {
				todo[x.Message.Id] = gone
			}
		}
		if h.HistoryId > 0 {
			next = strconv.FormatUint(h.HistoryId, 10)
		}
		if page = h.NextPageToken; page == "" {
			break
		}
	}
	lists := map[int][]string{}
	for id, what := range todo {
		lists[what] = append(lists[what], id)
	}
	if n.Stored, err = s.store(ctx, lists[fetch]); err != nil {
		return n, "", err
	}
	n.Relabelled, n.Deleted, err = s.recheck(ctx, lists[relabel], lists[gone])
	return n, next, err
}

// gmailCompare goes through a complete listing. Only Gmail's answer about a message itself changes the cache.
func (s *syncer) gmailCompare(ctx context.Context, labels []*gmail.Label) (n counts, err error) {
	listing := map[string][]string{}
	list := func(label string, each func(id string)) error {
		for page := ""; ; {
			call := s.gmail.Messages.List("me").IncludeSpamTrash(true).MaxResults(500).PageToken(page).Fields("messages/id", "nextPageToken").Context(ctx)
			if label != "" {
				call = call.LabelIds(label)
			}
			var r *gmail.ListMessagesResponse
			if err := retry(ctx, func() (err error) { r, err = call.Do(); return }); err != nil {
				return err
			}
			for _, m := range r.Messages {
				each(m.Id)
			}
			if page = r.NextPageToken; page == "" {
				return nil
			}
		}
	}
	if err = list("", func(id string) { listing[id] = []string{} }); err != nil {
		return
	}
	for _, l := range labels {
		err = list(l.Id, func(id string) {
			if known, ok := listing[id]; ok {
				listing[id] = append(known, l.Id)
			}
		})
		if err != nil {
			return
		}
	}
	var diff struct {
		Missing    []string `json:"missing"`
		Extra      []string `json:"extra"`
		Relabelled []string `json:"relabelled"`
	}
	if err = s.cloud.call(ctx, "gmail_compare", map[string]any{"p_account": s.Account, "p_listing": listing}, &diff); err != nil {
		return
	}
	s.Log("%d messages listed: %d to download, %d with other labels, %d not listed", len(listing), len(diff.Missing), len(diff.Relabelled), len(diff.Extra))
	if n.Stored, err = s.store(ctx, diff.Missing); err != nil {
		return
	}
	n.Relabelled, n.Deleted, err = s.recheck(ctx, append(diff.Relabelled, diff.Extra...), nil)
	return
}

// each runs fn for every id on several workers and stops at the first error.
func each(ctx context.Context, ids []string, fn func(context.Context, string) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	queue := make(chan string)
	var wg sync.WaitGroup
	for range min(workers, len(ids)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range queue {
				if err := fn(ctx, id); err != nil {
					cancel(err)
				}
			}
		}()
	}
	for _, id := range ids {
		select {
		case queue <- id:
		case <-ctx.Done():
		}
	}
	close(queue)
	wg.Wait()
	return context.Cause(ctx)
}

func notFound(err error) bool {
	var e *googleapi.Error
	return errors.As(err, &e) && e.Code == http.StatusNotFound
}

// withholds tells whether Gmail refuses one message for a reason of its own. Now and then it does that for a
// while; the rest of the mailbox need not wait, and the weekly comparison asks for the message again.
func withholds(err error) bool {
	var e *googleapi.Error
	return errors.As(err, &e) && e.Code == http.StatusBadRequest && strings.Contains(e.Error(), "failedPrecondition")
}

func (s *syncer) skip(id string) {
	s.withheld.Add(1)
	s.Log("Gmail does not hand over message %s; going on without it", id)
}

// recheck asks for the labels each message has now and drops the ones that no longer exist.
func (s *syncer) recheck(ctx context.Context, ids, gone []string) (relabelled, deleted int, err error) {
	var mu sync.Mutex
	labels := map[string][]string{}
	deletions := append([]string{}, gone...)
	err = each(ctx, ids, func(ctx context.Context, id string) error {
		var m *gmail.Message
		err := retry(ctx, func() (err error) {
			m, err = s.gmail.Messages.Get("me", id).Format("minimal").Context(ctx).Do()
			return
		})
		mu.Lock()
		defer mu.Unlock()
		if notFound(err) {
			deletions = append(deletions, id)
			return nil
		}
		if withholds(err) {
			s.skip(id)
			return nil
		}
		if err == nil {
			labels[id] = some(m.LabelIds)
		}
		return err
	})
	if err != nil || len(labels)+len(deletions) == 0 {
		return 0, 0, err
	}
	err = s.cloud.call(ctx, "gmail_change", map[string]any{"p_account": s.Account,
		"p_changes": map[string]any{"labels": labels, "deleted": deletions}}, nil)
	return len(labels), len(deletions), err
}

// store downloads messages and saves them batch by batch.
func (s *syncer) store(ctx context.Context, ids []string) (stored int, err error) {
	if len(ids) == 0 {
		return 0, nil
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	records := make(chan json.RawMessage, workers)
	saved := make(chan struct{})
	var refused error
	go func() {
		defer close(saved)
		var batch []json.RawMessage
		size := 0
		flush := func() {
			if len(batch) == 0 {
				return
			}
			n, err := s.save(ctx, batch)
			stored += n
			var e *cloudError
			if errors.As(err, &e) && e.Status < 500 && e.Status != http.StatusUnauthorized && e.Status != http.StatusForbidden {
				refused = err // one message the database will not take; the rest goes on
			} else if err != nil {
				cancel(err)
			}
			if stored/10000 > (stored-n)/10000 {
				s.Log("%d of %d messages stored", stored, len(ids))
			}
			batch, size = nil, 0
		}
		for r := range records {
			if batch = append(batch, r); len(batch) >= batchMessages || size+len(r) > batchBytes {
				flush()
			} else {
				size += len(r)
			}
		}
		if ctx.Err() == nil {
			flush()
		}
	}()
	err = each(ctx, ids, func(ctx context.Context, id string) error {
		record, err := s.download(ctx, id)
		if err != nil || record == nil {
			return err
		}
		select {
		case records <- record:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	})
	close(records)
	<-saved
	if err == nil {
		err = context.Cause(ctx)
	}
	if err == nil {
		err = refused
	}
	return stored, err
}

func (s *syncer) save(ctx context.Context, batch []json.RawMessage) (int, error) {
	var n int
	err := s.cloud.call(ctx, "gmail_store", map[string]any{"p_account": s.Account, "p_messages": batch}, &n)
	var e *cloudError
	if errors.As(err, &e) && e.Status != http.StatusUnauthorized && e.Status != http.StatusForbidden && len(batch) > 1 {
		half := len(batch) / 2
		a, one := s.save(ctx, batch[:half])
		b, two := s.save(ctx, batch[half:])
		return a + b, errors.Join(one, two)
	}
	return n, err
}

// download returns nothing for a message that is gone.
func (s *syncer) download(ctx context.Context, id string) (json.RawMessage, error) {
	var m *gmail.Message
	err := retry(ctx, func() (err error) { m, err = s.gmail.Messages.Get("me", id).Format("full").Context(ctx).Do(); return })
	if notFound(err) {
		return nil, nil
	}
	if withholds(err) {
		s.skip(id)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	record, err := newMessage(m, func(attachmentID string) (string, error) {
		var b *gmail.MessagePartBody
		err := retry(ctx, func() (err error) {
			b, err = s.gmail.Messages.Attachments.Get("me", id, attachmentID).Context(ctx).Do()
			return
		})
		if err != nil {
			return "", err
		}
		return b.Data, nil
	})
	if withholds(err) {
		s.skip(id)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return encode(record)
}

const personFields = "addresses,ageRanges,biographies,birthdays,calendarUrls,clientData,coverPhotos,emailAddresses,events,externalIds," +
	"genders,imClients,interests,locales,locations,memberships,metadata,miscKeywords,names,nicknames,occupations,organizations," +
	"phoneNumbers,photos,relations,sipAddresses,skills,urls,userDefined"

func (s *syncer) syncContacts(ctx context.Context, from state) (n counts, cursor string, err error) {
	groups := []map[string]any{}
	for page := ""; ; {
		var r *people.ListContactGroupsResponse
		err = retry(ctx, func() (err error) {
			r, err = s.people.ContactGroups.List().PageSize(1000).PageToken(page).GroupFields("name,groupType,memberCount").Context(ctx).Do()
			return
		})
		if err != nil {
			return
		}
		for _, g := range r.ContactGroups {
			groups = append(groups, map[string]any{"resource_name": g.ResourceName, "name": g.Name, "type": g.GroupType, "member_count": g.MemberCount})
		}
		if page = r.NextPageToken; page == "" {
			break
		}
	}
	n.Full = s.full(from)
	contacts, deleted := []*contact{}, []string{}
	list := func() error {
		contacts, deleted = contacts[:0], deleted[:0]
		for page := ""; ; {
			call := s.people.People.Connections.List("people/me").PersonFields(personFields).PageSize(1000).RequestSyncToken(true).PageToken(page).Context(ctx)
			if !n.Full {
				call = call.SyncToken(from.Cursor)
			}
			var r *people.ListConnectionsResponse
			if err := retry(ctx, func() (err error) { r, err = call.Do(); return }); err != nil {
				return err
			}
			for _, p := range r.Connections {
				if p.Metadata != nil && p.Metadata.Deleted {
					deleted = append(deleted, p.ResourceName)
				} else {
					contacts = append(contacts, newContact(p))
				}
			}
			if r.NextSyncToken != "" {
				cursor = r.NextSyncToken
			}
			if page = r.NextPageToken; page == "" {
				return nil
			}
		}
	}
	err = list()
	var e *googleapi.Error
	if !n.Full && errors.As(err, &e) && (e.Code == http.StatusBadRequest || e.Code == http.StatusGone) && strings.Contains(e.Body, "EXPIRED_SYNC_TOKEN") {
		n.Full = true
		err = list()
	}
	if err != nil {
		return
	}
	err = s.cloud.call(ctx, "contacts_store", map[string]any{"p_account": s.Account, "p_contacts": contacts, "p_groups": groups,
		"p_deleted": deleted, "p_full": n.Full}, nil)
	n.Stored, n.Deleted = len(contacts), len(deleted)
	return
}

// unreachable tells a connection that failed from an answer that says no.
func unreachable(err error) bool {
	var refused *oauth2.RetrieveError
	var network net.Error
	return !errors.As(err, &refused) && errors.As(err, &network)
}

var firstWait = time.Second

// retry repeats what a rate limit, a busy server or a lost connection stopped, for about two minutes.
func retry(ctx context.Context, fn func() error) error {
	wait := firstWait
	for try := 1; ; try++ {
		err := fn()
		var g *googleapi.Error
		var c *cloudError
		again := false
		switch {
		case err == nil:
			return nil
		case errors.As(err, &g):
			again = g.Code == 429 || g.Code >= 500 || g.Code == 403 && strings.Contains(strings.ToLower(g.Body), "ratelimitexceeded") || withholds(err)
		case errors.As(err, &c):
			again = c.Status == 429 || c.Status == 502 || c.Status == 503
		default:
			again = unreachable(err)
		}
		if !again || try == 7 || ctx.Err() != nil {
			return err
		}
		select {
		case <-time.After(wait + time.Duration(rand.Int63n(int64(wait)))):
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		wait *= 2
	}
}
