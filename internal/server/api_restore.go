package server

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"path"
	"slices"
	"strconv"
	"time"

	"github.com/bradyloveland/pbcmanager/internal/backups"
	"github.com/bradyloveland/pbcmanager/internal/bundle"
	"github.com/bradyloveland/pbcmanager/internal/store"
)

// streamed is what a handler returns when it has written the response
// itself (a download).
type streamed struct{}

// fileRef reads which backup, folder and path a files request is about, and
// checks them against the job.
func (s *Server) fileRef(r *http.Request) (*store.Job, *store.Destination, backups.FileRef, error) {
	q := r.URL.Query()
	j, err := s.store.GetJob(r.PathValue("id"))
	if err != nil {
		return nil, nil, backups.FileRef{}, &apiError{http.StatusNotFound, "That job doesn't exist anymore."}
	}
	if !slices.Contains(j.Destinations, q.Get("destination")) {
		return nil, nil, backups.FileRef{}, badRequest("This job doesn't back up to that destination.")
	}
	d, err := s.store.GetDestination(q.Get("destination"))
	if err != nil {
		return nil, nil, backups.FileRef{}, badRequest("That destination doesn't exist anymore.")
	}
	archive := q.Get("archive")
	if !slices.ContainsFunc(j.Shares, func(sh bundle.Share) bool { return sh.Archive == archive }) {
		return nil, nil, backups.FileRef{}, badRequest("This job doesn't back up a folder saved as %s.", archive)
	}
	t, _ := strconv.ParseInt(q.Get("time"), 10, 64)
	if t <= 0 {
		return nil, nil, backups.FileRef{}, badRequest("Pick a backup.")
	}
	p := q.Get("path")
	if p == "" {
		p = "/"
	}
	p, err = bundle.CleanArchivePath(p)
	if err != nil {
		return nil, nil, backups.FileRef{}, badRequest("%s.", capitalize(err.Error()))
	}
	ref := backups.FileRef{BackupID: j.BackupID, Time: t, Archive: backups.Archive{Name: archive, Split: q.Get("split") == "1"}, Path: p}
	return j, d, ref, nil
}

func pbsError(err error) error {
	if errors.Is(err, backups.ErrNoClient) {
		return badRequest("%s.", err.Error())
	}
	return &apiError{http.StatusBadGateway, capitalize(err.Error()) + "."}
}

// apiJobFiles lists a folder in one of a job's backups.
func (s *Server) apiJobFiles(w http.ResponseWriter, r *http.Request) (any, error) {
	j, d, ref, err := s.fileRef(r)
	if err != nil {
		return nil, err
	}
	encrypted := map[string]any{"entries": []any{}, "encrypted": true, "error": capitalize(backups.ErrEncrypted.Error()) + "."}
	if j.Keyfile != "" {
		return encrypted, nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	entries, err := s.pbs.ListFiles(ctx, d, ref)
	if errors.Is(err, backups.ErrEncrypted) {
		return encrypted, nil
	}
	if err != nil {
		return nil, pbsError(err)
	}
	return map[string]any{"entries": entries, "encrypted": false, "error": ""}, nil
}

// apiJobDownload sends a file from a backup, or a folder as a zip file.
func (s *Server) apiJobDownload(w http.ResponseWriter, r *http.Request) (any, error) {
	j, d, ref, err := s.fileRef(r)
	if err != nil {
		return nil, err
	}
	if j.Keyfile != "" {
		return nil, badRequest("%s.", capitalize(backups.ErrEncrypted.Error()))
	}
	name := path.Base(ref.Path)
	if ref.Path == "/" {
		name = ref.Archive.Name
	}
	if r.URL.Query().Get("folder") == "1" {
		name += ".zip"
	}
	started := false
	err = s.pbs.Download(r.Context(), d, ref, func() {
		started = true
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
	}, w)
	if err != nil && !started {
		return nil, pbsError(err)
	}
	return streamed{}, nil
}

// apiJobRestore starts restoring files from one of a job's backups to its
// client.
func (s *Server) apiJobRestore(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		DestinationID string   `json:"destination_id"`
		Snapshot      int64    `json:"snapshot"`
		Archive       string   `json:"archive"`
		Paths         []string `json:"paths"`
		Folder        string   `json:"folder"`
		Overwrite     bool     `json:"overwrite"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	j, err := s.store.GetJob(r.PathValue("id"))
	if err != nil {
		return nil, &apiError{http.StatusNotFound, "That job doesn't exist anymore."}
	}
	if !slices.Contains(j.Destinations, in.DestinationID) {
		return nil, badRequest("This job doesn't back up to that destination.")
	}
	if !slices.ContainsFunc(j.Shares, func(sh bundle.Share) bool { return sh.Archive == in.Archive }) {
		return nil, badRequest("This job doesn't back up a folder saved as %s.", in.Archive)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	rs, err := s.clients.StartRestore(ctx, bundle.RestoreRequest{JobID: j.ID, DestinationID: in.DestinationID, Snapshot: in.Snapshot,
		Archive: in.Archive, Paths: in.Paths, Folder: in.Folder, Overwrite: in.Overwrite})
	if err != nil {
		return nil, clientError(err)
	}
	return map[string]any{"restore": s.restoreView(rs)}, nil
}

func (s *Server) restoreView(r *store.Restore) map[string]any {
	name := ""
	if c, err := s.store.GetClient(r.ClientID); err == nil {
		name = c.Name
	}
	folder := ""
	if j, err := s.store.GetJob(r.JobID); err == nil {
		for _, sh := range j.Shares {
			if sh.Archive == r.Archive {
				folder = sh.Path
			}
		}
	}
	return map[string]any{"restore": r, "client_name": name, "folder_path": folder}
}

func (s *Server) apiRestores(w http.ResponseWriter, r *http.Request) (any, error) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := s.store.ListRestores(r.URL.Query().Get("job"), false, limit)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, len(list))
	for i, rs := range list {
		out[i] = s.restoreView(rs)
	}
	return map[string]any{"restores": out}, nil
}

// apiRestore returns a restore with its log, asking the client for the
// latest while it's running.
func (s *Server) apiRestore(w http.ResponseWriter, r *http.Request) (any, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	rs, err := s.clients.RefreshRestore(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		return nil, &apiError{http.StatusNotFound, "That restore isn't kept anymore."}
	}
	warning := ""
	if err != nil {
		if rs == nil {
			return nil, err
		}
		warning = "Couldn't ask the client for the latest: " + capitalize(clientError(err).Error())
	}
	v := s.restoreView(rs)
	v["log"], v["warning"] = rs.Log, warning
	return v, nil
}

func (s *Server) apiRestoreCancel(w http.ResponseWriter, r *http.Request) (any, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	if err := s.clients.CancelRestore(ctx, r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &apiError{http.StatusNotFound, "That restore isn't kept anymore."}
		}
		return nil, clientError(err)
	}
	return map[string]any{"ok": true}, nil
}
