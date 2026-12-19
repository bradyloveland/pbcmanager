package bundle

import (
	"errors"
	"path"
	"regexp"
	"strings"
	"time"
)

// RestoreIDRE matches a restore's ID. It's used in file and systemd unit
// names.
var RestoreIDRE = regexp.MustCompile(`^r[0-9]{8}-[0-9]{6}-[a-f0-9]{6}$`)

// MaxRestorePaths is how many files and folders one restore can pick.
const MaxRestorePaths = 1000

// RestoreRequest is what the server asks a client to restore.
type RestoreRequest struct {
	ID            string `json:"id"`
	JobID         string `json:"job_id"`
	DestinationID string `json:"destination_id"`
	// Snapshot is the backup's time (unix seconds).
	Snapshot int64 `json:"snapshot"`
	// Archive is the job folder's archive name (without .pxar).
	Archive string `json:"archive"`
	// Paths are inside the archive, starting with "/". "/" alone is
	// everything in it.
	Paths []string `json:"paths"`
	// Folder is where to restore to; empty means where the files came from.
	Folder string `json:"folder"`
	// Overwrite replaces files that already exist; otherwise they're kept
	// and the backup's copy is skipped.
	Overwrite bool `json:"overwrite"`
}

// Restore statuses are the run statuses: Running, Success, Failed, Cancelled.

// Restore is a restore as the client reports it.
type Restore struct {
	RestoreRequest
	Status  string `json:"status"`
	Target  string `json:"target"` // the folder files went to
	Started int64  `json:"started"`
	Ended   int64  `json:"ended"`
	Summary string `json:"summary"`
	// Restored and Skipped count files (and other entries) when known.
	Restored int `json:"restored"`
	Skipped  int `json:"skipped"`
}

// RestoreStatus is a client's answer about one restore.
type RestoreStatus struct {
	Restore Restore  `json:"restore"`
	Log     LogChunk `json:"log"`
}

// NewRestoreID makes a restore ID from the time and some random hex.
func NewRestoreID(now time.Time, random string) string {
	return "r" + now.UTC().Format("20060102-150405") + "-" + random
}

// CleanArchivePath checks a path inside an archive and returns it in its
// clean form.
func CleanArchivePath(p string) (string, error) {
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\n\x00") {
		return "", errors.New("paths inside a backup start with /")
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return "", errors.New(`paths inside a backup can't contain ".."`)
		}
	}
	return path.Clean(p), nil
}

// Check validates a restore request.
func (r *RestoreRequest) Check() error {
	switch {
	case !RestoreIDRE.MatchString(r.ID):
		return errors.New("invalid restore ID")
	case !IDRE.MatchString(r.JobID), !IDRE.MatchString(r.DestinationID):
		return errors.New("invalid job or destination")
	case r.Snapshot <= 0:
		return errors.New("no backup picked")
	case !ArchiveRE.MatchString(r.Archive):
		return errors.New("invalid archive name")
	case len(r.Paths) == 0:
		return errors.New("pick at least one file or folder to restore")
	case len(r.Paths) > MaxRestorePaths:
		return errors.New("too many files picked; pick their folder instead")
	}
	for i, p := range r.Paths {
		c, err := CleanArchivePath(p)
		if err != nil {
			return err
		}
		r.Paths[i] = c
	}
	if r.Folder != "" {
		if !strings.HasPrefix(r.Folder, "/") || strings.ContainsAny(r.Folder, "\n\x00") {
			return errors.New("the folder to restore to must be a full path, starting with /")
		}
		r.Folder = path.Clean(r.Folder)
	}
	return nil
}

// RestorePattern turns a path inside an archive into a proxmox-backup-client
// --pattern that matches only that path: anchored at the archive's root, with
// the characters patterns treat specially escaped.
func RestorePattern(p string) string {
	var b strings.Builder
	for _, c := range p {
		switch c {
		case '\\', '*', '?', '[', ']':
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// SnapshotPath is the snapshot as proxmox-backup-client names it.
func SnapshotPath(backupID string, t int64) string {
	return "host/" + backupID + "/" + time.Unix(t, 0).UTC().Format("2006-01-02T15:04:05Z")
}
