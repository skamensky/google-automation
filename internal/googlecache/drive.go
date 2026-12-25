package googlecache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	drive "google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"
)

// driveBatch files are one request to the cloud, about a megabyte.
const driveBatch = 1000

const driveFields = "id,name,mimeType,fileExtension,size,description,parents,owners(emailAddress,displayName),ownedByMe,shared," +
	"sharingUser(emailAddress,displayName),sharedWithMeTime,createdTime,modifiedTime,lastModifyingUser(emailAddress),modifiedByMeTime," +
	"viewedByMeTime,webViewLink,md5Checksum,starred,trashed,trashedTime,shortcutDetails(targetId,targetMimeType),driveId"

// file holds the columns of cache.drive_files that come from Drive.
type file struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	MimeType       string   `json:"mime_type"`
	Extension      *string  `json:"extension"`
	Size           *int64   `json:"size"`
	Description    *string  `json:"description"`
	Parents        []string `json:"parent_ids"`
	Owner          *string  `json:"owner"`
	OwnerName      *string  `json:"owner_name"`
	OwnedByMe      bool     `json:"owned_by_me"`
	Shared         bool     `json:"shared"`
	SharedBy       *string  `json:"shared_by"`
	SharedByName   *string  `json:"shared_by_name"`
	SharedAt       *string  `json:"shared_at"`
	CreatedAt      *string  `json:"created_at"`
	ModifiedAt     *string  `json:"modified_at"`
	ModifiedBy     *string  `json:"modified_by"`
	ModifiedByMeAt *string  `json:"modified_by_me_at"`
	ViewedAt       *string  `json:"viewed_at"`
	Link           *string  `json:"link"`
	MD5            *string  `json:"md5"`
	Starred        bool     `json:"starred"`
	Trashed        bool     `json:"trashed"`
	TrashedAt      *string  `json:"trashed_at"`
	Target         *string  `json:"shortcut_target_id"`
	TargetMimeType *string  `json:"shortcut_target_mime_type"`
	Fingerprint    string   `json:"fingerprint"`
}

func newFile(f *drive.File) (*file, error) {
	known := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	out := &file{ID: f.Id, Name: f.Name, MimeType: f.MimeType, Extension: known(f.FileExtension), Description: known(f.Description),
		Parents: some(f.Parents), OwnedByMe: f.OwnedByMe, Shared: f.Shared, SharedAt: known(f.SharedWithMeTime), CreatedAt: known(f.CreatedTime),
		ModifiedAt: known(f.ModifiedTime), ModifiedByMeAt: known(f.ModifiedByMeTime), ViewedAt: known(f.ViewedByMeTime),
		Link: known(f.WebViewLink), MD5: known(f.Md5Checksum), Starred: f.Starred, Trashed: f.Trashed, TrashedAt: known(f.TrashedTime)}
	if out.MimeType != "application/vnd.google-apps.folder" && out.MimeType != "application/vnd.google-apps.shortcut" {
		out.Size = &f.Size
	}
	if len(f.Owners) > 0 {
		out.Owner, out.OwnerName = known(strings.ToLower(f.Owners[0].EmailAddress)), known(f.Owners[0].DisplayName)
	}
	if u := f.SharingUser; u != nil {
		out.SharedBy, out.SharedByName = known(strings.ToLower(u.EmailAddress)), known(u.DisplayName)
	}
	if u := f.LastModifyingUser; u != nil {
		out.ModifiedBy = known(strings.ToLower(u.EmailAddress))
	}
	if d := f.ShortcutDetails; d != nil {
		out.Target, out.TargetMimeType = known(d.TargetId), known(d.TargetMimeType)
	}
	data, err := json.Marshal(out)
	sum := sha256.Sum256(data)
	out.Fingerprint = hex.EncodeToString(sum[:8])
	return out, err
}

// syncDrive copies the list of files he owns or that are shared with him. Whatever has a driveId lives in
// a shared drive and is left out.
func (s *syncer) syncDrive(ctx context.Context, from state) (n counts, cursor string, err error) {
	var root *drive.File
	err = retry(ctx, func() (err error) {
		root, err = s.drive.Files.Get("root").Fields("id", "owners(emailAddress)").Context(ctx).Do()
		return
	})
	if err != nil {
		return
	}
	if len(root.Owners) == 0 || !strings.EqualFold(root.Owners[0].EmailAddress, s.Account) {
		return n, "", errors.New("the signed-in Google account is not the one named by --account")
	}
	if !s.full(from) {
		n, cursor, err = s.driveChanges(ctx, root.Id, from.Cursor)
		var e *googleapi.Error
		if !errors.As(err, &e) || e.Code != http.StatusBadRequest && e.Code != http.StatusNotFound && e.Code != http.StatusGone {
			return
		}
		s.Log("Drive no longer takes the saved position")
	}
	// Read before the listing, so whatever happens meanwhile comes with the next sync.
	var start *drive.StartPageToken
	if err = retry(ctx, func() (err error) { start, err = s.drive.Changes.GetStartPageToken().Context(ctx).Do(); return }); err != nil {
		return
	}
	n, err = s.driveCompare(ctx, root.Id)
	n.Full = true
	return n, start.StartPageToken, err
}

// driveChanges applies what happened since the cursor. It also asks for changes in shared drives, because
// that is how a file that moved into one shows up.
func (s *syncer) driveChanges(ctx context.Context, root, cursor string) (n counts, next string, err error) {
	files, gone := map[string]*file{}, map[string]bool{}
	for page := cursor; page != ""; {
		var r *drive.ChangeList
		err = retry(ctx, func() (err error) {
			r, err = s.drive.Changes.List(page).IncludeItemsFromAllDrives(true).SupportsAllDrives(true).IncludeRemoved(true).PageSize(1000).
				Fields("nextPageToken", "newStartPageToken", "changes(changeType,fileId,removed,file("+driveFields+"))").Context(ctx).Do()
			return
		})
		if err != nil {
			return
		}
		for _, c := range r.Changes {
			if c.ChangeType != "file" {
				continue
			}
			delete(files, c.FileId)
			delete(gone, c.FileId)
			if c.Removed || c.File == nil || c.File.DriveId != "" {
				gone[c.FileId] = true
			} else if files[c.FileId], err = newFile(c.File); err != nil {
				return
			}
		}
		page, next = r.NextPageToken, r.NewStartPageToken
	}
	if next == "" {
		return n, "", errors.New("Drive sent no position to go on from")
	}
	if len(files)+len(gone) == 0 {
		return
	}
	n, err = s.driveStore(ctx, root, files, gone)
	return
}

// driveCompare goes through a complete listing and stores what is new or different.
func (s *syncer) driveCompare(ctx context.Context, root string) (n counts, err error) {
	files, listing := map[string]*file{}, map[string]string{}
	for page := ""; ; {
		var r *drive.FileList
		err = retry(ctx, func() (err error) {
			r, err = s.drive.Files.List().Corpora("user").PageSize(1000).PageToken(page).
				Fields("nextPageToken", "incompleteSearch", "files("+driveFields+")").Context(ctx).Do()
			return
		})
		if err != nil {
			return
		}
		if r.IncompleteSearch {
			return n, errors.New("Drive's listing is incomplete")
		}
		for _, f := range r.Files {
			if f.DriveId != "" {
				continue
			}
			if files[f.Id], err = newFile(f); err != nil {
				return
			}
			listing[f.Id] = files[f.Id].Fingerprint
		}
		if page = r.NextPageToken; page == "" {
			break
		}
	}
	var diff struct {
		Store []string `json:"store"`
		Extra []string `json:"extra"`
	}
	if err = s.cloud.call(ctx, "drive_compare", map[string]any{"p_account": s.Account, "p_listing": listing}, &diff); err != nil {
		return
	}
	s.Log("%d Drive files listed: %d to store, %d not listed", len(listing), len(diff.Store), len(diff.Extra))
	if len(listing) == 0 && len(diff.Extra) > 0 {
		return n, errors.New("an empty listing would delete every Drive file")
	}
	store := map[string]*file{}
	for _, id := range diff.Store {
		store[id] = files[id]
	}
	// A listing taken while files change can miss one, so Drive is asked about each. His own file stays;
	// one of someone else's that the listing leaves out is no longer among those shared with him.
	var mu sync.Mutex
	gone := map[string]bool{}
	err = each(ctx, diff.Extra, func(ctx context.Context, id string) error {
		var f *drive.File
		err := retry(ctx, func() (err error) {
			f, err = s.drive.Files.Get(id).SupportsAllDrives(true).Fields(driveFields).Context(ctx).Do()
			return
		})
		mu.Lock()
		defer mu.Unlock()
		if notFound(err) || err == nil && (f.DriveId != "" || !f.OwnedByMe) {
			gone[id] = true
			return nil
		}
		if err == nil {
			store[id], err = newFile(f)
		}
		return err
	})
	if err != nil {
		return
	}
	return s.driveStore(ctx, root, store, gone)
}

// driveStore saves files batch by batch. The last call also deletes and brings the folder paths up to date.
func (s *syncer) driveStore(ctx context.Context, root string, files map[string]*file, gone map[string]bool) (n counts, err error) {
	deleted := []string{}
	for id := range gone {
		deleted = append(deleted, id)
	}
	batch := make([]*file, 0, driveBatch)
	send := func(deleted []string, root *string) error {
		var done struct{ Stored, Deleted int }
		err := s.cloud.call(ctx, "drive_store", map[string]any{"p_account": s.Account, "p_files": batch, "p_deleted": deleted, "p_root": root}, &done)
		n.Stored += done.Stored
		n.Deleted += done.Deleted
		batch = batch[:0]
		return err
	}
	for _, f := range files {
		if batch = append(batch, f); len(batch) == driveBatch {
			if err = send([]string{}, nil); err != nil {
				return
			}
		}
	}
	return n, send(deleted, &root)
}
