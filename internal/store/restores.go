package store

import (
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/bradyloveland/pbcmanager/internal/bundle"
)

// Restore is a restore as the server knows it.
type Restore struct {
	bundle.Restore
	ClientID        string `json:"client_id"`
	JobName         string `json:"job_name"`
	DestinationName string `json:"destination_name"`
	// Log is the client's log, saved once the restore has finished.
	Log string `json:"-"`
}

// keepRestores is how many restores the server remembers.
const keepRestores = 500

// maxRestoreLog caps a saved restore log.
const maxRestoreLog = 1 << 20

const restoreCols = `id, client_id, job_id, job_name, destination_id, destination_name, snapshot, archive, paths, folder,
	overwrite, target, status, summary, restored, skipped, started, ended, log`

func scanRestore(row interface{ Scan(...any) error }) (*Restore, error) {
	var r Restore
	var paths string
	var overwrite int
	err := row.Scan(&r.ID, &r.ClientID, &r.JobID, &r.JobName, &r.DestinationID, &r.DestinationName, &r.Snapshot, &r.Archive,
		&paths, &r.Folder, &overwrite, &r.Target, &r.Status, &r.Summary, &r.Restored, &r.Skipped, &r.Started, &r.Ended, &r.Log)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.Overwrite = overwrite == 1
	if json.Unmarshal([]byte(paths), &r.Paths) != nil || r.Paths == nil {
		r.Paths = []string{}
	}
	return &r, nil
}

// SaveRestore adds or updates a restore, and forgets the oldest beyond the
// limit.
func (s *Store) SaveRestore(r *Restore) error {
	paths, _ := json.Marshal(r.Paths)
	overwrite := 0
	if r.Overwrite {
		overwrite = 1
	}
	if len(r.Log) > maxRestoreLog {
		r.Log = r.Log[len(r.Log)-maxRestoreLog:]
	}
	_, err := s.db.Exec(`INSERT INTO restores (`+restoreCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET target=excluded.target, status=excluded.status, summary=excluded.summary,
		restored=excluded.restored, skipped=excluded.skipped, ended=excluded.ended, log=excluded.log`,
		r.ID, r.ClientID, r.JobID, r.JobName, r.DestinationID, r.DestinationName, r.Snapshot, r.Archive, string(paths), r.Folder,
		overwrite, r.Target, r.Status, r.Summary, r.Restored, r.Skipped, r.Started, r.Ended, r.Log)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`DELETE FROM restores WHERE id NOT IN (SELECT id FROM restores ORDER BY started DESC, rowid DESC LIMIT ?)`, keepRestores)
	return err
}

// GetRestore returns one restore.
func (s *Store) GetRestore(id string) (*Restore, error) {
	return scanRestore(s.db.QueryRow(`SELECT `+restoreCols+` FROM restores WHERE id = ?`, id))
}

// ListRestores returns restores, newest first: a job's, or all of them
// (jobID ""), or only those still running.
func (s *Store) ListRestores(jobID string, runningOnly bool, limit int) ([]*Restore, error) {
	if limit <= 0 || limit > keepRestores {
		limit = keepRestores
	}
	q, args := `SELECT `+restoreCols+` FROM restores WHERE 1=1`, []any{}
	if jobID != "" {
		q += ` AND job_id = ?`
		args = append(args, jobID)
	}
	if runningOnly {
		q += ` AND status = ?`
		args = append(args, bundle.Running)
	}
	rows, err := s.db.Query(q+` ORDER BY started DESC, rowid DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Restore{}
	for rows.Next() {
		r, err := scanRestore(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
