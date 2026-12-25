package googlecache

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	drive "google.golang.org/api/drive/v3"
)

// shelf is a Drive and a cloud that keeps what it is sent.
type shelf struct {
	sync.Mutex
	files    map[string]*drive.File // what Drive has
	unlisted map[string]bool        // files Drive hands over but leaves out of a listing
	changes  map[string]string      // position -> answer
	broken   bool                   // the cloud refuses to store
	stored   map[string]file
	paths    int // how often the cloud was asked to work out paths
	done     map[string]any
	calls    []string
}

func (w *shelf) serve(rw http.ResponseWriter, r *http.Request) {
	w.Lock()
	defer w.Unlock()
	answer := func(v any) { json.NewEncoder(rw).Encode(v) }
	path, q := r.URL.Path, r.URL.Query()
	id := path[strings.LastIndex(path, "/")+1:]
	if !strings.HasPrefix(path, "/rest/") {
		w.calls = append(w.calls, path)
		if r.Method != http.MethodGet || q.Get("alt") == "media" {
			panic("the sync may only read metadata: " + r.Method + path)
		}
	}
	switch {
	case path == "/files/root":
		answer(map[string]any{"id": "ROOT", "owners": []any{map[string]any{"emailAddress": "Me@example.invalid"}}})
	case path == "/files":
		if q.Get("includeItemsFromAllDrives") == "true" || q.Get("corpora") != "user" {
			panic("the listing reaches into shared drives")
		}
		var ids []string
		for id := range w.files {
			if !w.unlisted[id] {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		from := 0
		fmt.Sscan(q.Get("pageToken"), &from)
		page := drive.FileList{}
		for _, id := range ids[from:min(from+1000, len(ids))] {
			page.Files = append(page.Files, w.files[id])
		}
		if from+1000 < len(ids) {
			page.NextPageToken = fmt.Sprint(from + 1000)
		}
		answer(page)
	case path == "/changes/startPageToken":
		answer(map[string]any{"startPageToken": "50"})
	case path == "/changes":
		if q.Get("includeItemsFromAllDrives") != "true" || q.Get("supportsAllDrives") != "true" {
			panic("a move into a shared drive would go unseen")
		}
		if a, ok := w.changes[q.Get("pageToken")]; ok {
			io.WriteString(rw, a)
		} else {
			http.Error(rw, `{"error":{"code":400,"message":"Invalid Value"}}`, 400)
		}
	case strings.HasPrefix(path, "/files/"):
		if f := w.files[id]; f != nil {
			answer(f)
		} else {
			http.Error(rw, `{"error":{"code":404}}`, 404)
		}
	case strings.HasPrefix(path, "/rest/"):
		var in struct {
			Files   []file            `json:"p_files"`
			Deleted []string          `json:"p_deleted"`
			Root    *string           `json:"p_root"`
			Listing map[string]string `json:"p_listing"`
		}
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &in)
		switch id {
		case "drive_compare":
			diff := map[string][]string{}
			for id, print := range in.Listing {
				if w.stored[id].Fingerprint != print {
					diff["store"] = append(diff["store"], id)
				}
			}
			for id := range w.stored {
				if _, ok := in.Listing[id]; !ok {
					diff["extra"] = append(diff["extra"], id)
				}
			}
			answer(diff)
		case "drive_store":
			if w.broken && in.Root != nil {
				http.Error(rw, `{"code":"XX000","message":"bad"}`, 400)
				return
			}
			var n struct {
				Stored  int `json:"stored"`
				Deleted int `json:"deleted"`
			}
			for _, f := range in.Files {
				if w.stored[f.ID].Fingerprint != f.Fingerprint {
					w.stored[f.ID] = f
					n.Stored++
				}
			}
			for _, id := range in.Deleted {
				if _, ok := w.stored[id]; ok {
					delete(w.stored, id)
					n.Deleted++
				}
			}
			if in.Root != nil {
				if *in.Root != "ROOT" {
					panic("root " + *in.Root)
				}
				w.paths++
			}
			answer(n)
		case "sync_done":
			w.done = nil
			json.Unmarshal(body, &w.done)
		}
	default:
		panic(path)
	}
}

func TestFile(t *testing.T) {
	f, err := newFile(&drive.File{Id: "1", Name: "חוזה.pdf", MimeType: "application/pdf", Owners: []*drive.User{{EmailAddress: "Them@Example.invalid", DisplayName: "Them"}},
		SharingUser: &drive.User{EmailAddress: "Who@Example.invalid"}, SharedWithMeTime: "2026-01-02T03:04:05Z"})
	if err != nil || *f.Owner != "them@example.invalid" || *f.SharedBy != "who@example.invalid" || f.SharedByName != nil || *f.SharedAt == "" || f.Size == nil || f.MD5 != nil || f.Parents == nil {
		t.Fatalf("%+v %v", f, err)
	}
	a, _ := newFile(&drive.File{Id: "2", MimeType: "application/vnd.google-apps.shortcut", ShortcutDetails: &drive.FileShortcutDetails{TargetId: "1"}})
	b, _ := newFile(&drive.File{Id: "2", MimeType: "application/vnd.google-apps.shortcut", ShortcutDetails: &drive.FileShortcutDetails{TargetId: "1"}, Starred: true})
	if a.Size != nil || *a.Target != "1" || a.Fingerprint == b.Fingerprint || len(a.Fingerprint) != 16 {
		t.Fatalf("%+v %+v", a, b)
	}
}

func TestSyncDrive(t *testing.T) {
	firstWait = time.Millisecond
	w := &shelf{files: map[string]*drive.File{}, unlisted: map[string]bool{}, changes: map[string]string{}, stored: map[string]file{}}
	for i := range 2300 {
		id := fmt.Sprint("f", i)
		w.files[id] = &drive.File{Id: id, Name: id, OwnedByMe: i%2 == 0}
	}
	server := httptest.NewServer(http.HandlerFunc(w.serve))
	defer server.Close()
	d, _ := drive.New(server.Client())
	d.BasePath = server.URL + "/"
	s := &syncer{Options: Options{Account: "me@example.invalid", Log: t.Logf}, cloud: newCloud(Key{server.URL, "x"}), drive: d}
	now := time.Now()
	run := func(from state) (counts, error) {
		w.calls, w.paths = nil, 0
		return s.run(context.Background(), "drive", from, s.syncDrive)
	}
	same := func(what string) {
		t.Helper()
		want := map[string]string{}
		for id, f := range w.files {
			if r, _ := newFile(f); f.DriveId == "" {
				want[id] = r.Fingerprint
			}
		}
		have := map[string]string{}
		for id, f := range w.stored {
			have[id] = f.Fingerprint
		}
		if !maps.Equal(want, have) {
			t.Fatalf("%s: the copy differs: %d and %d files", what, len(want), len(have))
		}
	}

	// Interrupted before the end: no position is saved, and the next run stores only the rest.
	w.broken = true
	if n, err := run(state{}); err == nil || n.Stored != 2000 || w.done["p_cursor"] != nil {
		t.Fatalf("interrupted: %+v %v %v", n, err, w.done)
	}
	w.broken = false
	if n, err := run(state{}); err != nil || n != (counts{Full: true, Stored: 300}) || w.done["p_cursor"] != "50" || w.paths != 1 {
		t.Fatalf("going on: %+v %v %v", n, err, w.done)
	}
	same("first listing")

	// Renamed, new, removed, lost, moved into a shared drive, and a change of a shared drive itself, over two pages.
	w.files["f1"].Name, w.files["f1"].Parents = "renamed", []string{"f2"}
	w.files["new"] = &drive.File{Id: "new", Name: "new", OwnedByMe: true}
	delete(w.files, "f3")
	w.files["f4"].DriveId = "company"
	w.changes["50"] = `{"nextPageToken":"51","changes":[{"changeType":"file","fileId":"f1","file":{"id":"f1","name":"briefly"}},
		{"changeType":"file","fileId":"f3","removed":true},{"changeType":"drive","driveId":"company"},{"changeType":"file","fileId":"new","removed":true}]}`
	w.changes["51"] = `{"newStartPageToken":"60","changes":[{"changeType":"file","fileId":"f1","file":{"id":"f1","name":"renamed","parents":["f2"]}},
		{"changeType":"file","fileId":"new","file":{"id":"new","name":"new","ownedByMe":true}},
		{"changeType":"file","fileId":"f4","file":{"id":"f4","name":"f4","driveId":"company"}},
		{"changeType":"file","fileId":"theirs","file":{"id":"theirs","driveId":"company"}}]}`
	if n, err := run(state{"50", &now}); err != nil || n != (counts{Stored: 2, Deleted: 2}) || w.done["p_cursor"] != "60" || w.paths != 1 {
		t.Fatalf("changes: %+v %v %v", n, err, w.done)
	}
	same("changes")

	w.changes["60"] = `{"newStartPageToken":"60"}`
	if n, err := run(state{"60", &now}); err != nil || n.changed() || len(w.calls) != 2 || w.paths != 0 {
		t.Fatalf("nothing new: %+v %v %v", n, err, w.calls)
	}

	// A position Drive no longer takes, and changes that never came: the listing leaves out one file of his
	// that still exists, one no longer shared with him, one deleted and one now in a shared drive.
	w.unlisted["f6"], w.unlisted["f7"] = true, true
	w.files["f6"].Name = "still mine"
	delete(w.files, "f8")
	w.files["f10"].DriveId = "company"
	w.files["f12"].Trashed = true
	n, err := run(state{"gone", &now})
	if err != nil || n != (counts{Full: true, Stored: 2, Deleted: 3}) || w.done["p_cursor"] != "50" {
		t.Fatalf("comparison: %+v %v %v", n, err, w.done)
	}
	delete(w.files, "f7")
	same("comparison")
	if !w.stored["f12"].Trashed {
		t.Fatal("a file in the trash is not marked")
	}

	w.files = map[string]*drive.File{}
	if _, err := run(state{}); err == nil || len(w.stored) == 0 {
		t.Fatal("an empty listing deleted everything")
	}
	s.Account = "other@example.invalid"
	if _, err := run(state{}); err == nil {
		t.Fatal("synced another account")
	}
}
