package runner

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/bradyloveland/pbcmanager/internal/bundle"
)

// A client only restores backups it made itself. The server's PBS token can
// upload backups too, so without this check someone who took over the server
// could upload a backup of their own and restore it over the client's system
// files. PBS doesn't let a backup be replaced once it exists, so a snapshot
// this client wrote is one it can trust.

// SnapshotsDir holds the snapshots each job has made, per destination.
const SnapshotsDir = StateDir + "/snapshots"

// keepSnapshots bounds each list (a backup every hour for over two years).
const keepSnapshots = 20000

var startingRE = regexp.MustCompile(`(?m)^Starting backup: host/([^/\s]+)/(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ)`)

// snapshotsIn finds the snapshots a backup log says were started for
// backupID.
func snapshotsIn(log, backupID string) []int64 {
	var out []int64
	for _, m := range startingRE.FindAllStringSubmatch(log, -1) {
		if m[1] != backupID {
			continue
		}
		if t, err := time.Parse("2006-01-02T15:04:05Z", m[2]); err == nil {
			out = append(out, t.Unix())
		}
	}
	return out
}

func (e *Env) snapshotFile(jobID, destID string) string {
	return e.path(filepath.Join(SnapshotsDir, jobID+"-"+destID+".json"))
}

func (e *Env) loadSnapshots(jobID, destID string) []int64 {
	var times []int64
	if raw, err := os.ReadFile(e.snapshotFile(jobID, destID)); err == nil {
		json.Unmarshal(raw, &times)
	}
	return times
}

func (e *Env) addSnapshots(jobID, destID string, add []int64) {
	if len(add) == 0 {
		return
	}
	times := append(e.loadSnapshots(jobID, destID), add...)
	slices.Sort(times)
	times = slices.Compact(times)
	if len(times) > keepSnapshots {
		times = times[len(times)-keepSnapshots:]
	}
	data, _ := json.Marshal(times)
	_ = writeAtomic(e.snapshotFile(jobID, destID), data, 0o600)
}

// recordSnapshot notes the snapshot a successful backup made.
func (e *Env) recordSnapshot(job *bundle.Job, destID, runID string) {
	e.addSnapshots(job.ID, destID, snapshotsIn(head(filepath.Join(e.runDir(runID), "log"), 256<<10), job.BackupID))
}

// ownSnapshot reports whether this client made the job's snapshot at t on
// the destination. Snapshots from before this list was kept are found in
// the run logs the client still has, and added to it.
func (e *Env) ownSnapshot(job *bundle.Job, destID string, t int64) bool {
	if slices.Contains(e.loadSnapshots(job.ID, destID), t) {
		return true
	}
	var found []int64
	for _, id := range e.runIDs() {
		r, err := e.loadRun(id)
		if err != nil || r.JobID != job.ID || r.DestinationID != destID || r.Status != bundle.Success {
			continue
		}
		found = append(found, snapshotsIn(head(filepath.Join(e.runDir(id), "log"), 256<<10), job.BackupID)...)
	}
	e.addSnapshots(job.ID, destID, found)
	return slices.Contains(found, t)
}

// head reads the start of a file.
func head(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, _ := io.ReadAll(io.LimitReader(f, n))
	return string(raw)
}
