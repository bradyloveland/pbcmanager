package runner

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bradyloveland/pbcmanager/internal/bundle"
)

// restoreClient writes each --pattern path under the target, with the
// pattern's escapes removed; a path containing "dir" becomes a folder with
// two files. Without patterns it writes all.txt.
const restoreClient = `#!/bin/sh
echo "args: $*"
echo "secret=$(cat "$PBS_PASSWORD_FILE")"
case "$*" in *fail*) echo "Error: archive not found"; exit 255;; esac
case "$*" in *slow*) trap 'echo "stopping on SIGINT"; exit 130' INT; i=0; while [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done;; esac
dest="$4"; shift 4; any=
while [ $# -gt 0 ]; do
  if [ "$1" = --pattern ]; then p=$(printf %s "$2" | sed 's/\\\(.\)/\1/g'); any=1
    case "$p" in *dir*) mkdir -p "$dest$p"; echo backup > "$dest$p/one.txt"; echo backup > "$dest$p/two.txt";;
      *) mkdir -p "$(dirname "$dest$p")"; echo backup > "$dest$p";; esac
    shift 2
  else shift; fi
done
[ -n "$any" ] || { mkdir -p "$dest"; echo backup > "$dest/all.txt"; }
echo "restore complete"
`

func newRestoreEnv(t *testing.T, share string) *jobEnv {
	t.Helper()
	je := newJobEnv(t)
	if err := os.WriteFile(je.ClientBin, []byte(restoreClient), 0o755); err != nil {
		t.Fatal(err)
	}
	b := testBundle(share)
	b.Jobs[0].Keyfile, b.Jobs[0].KeyfilePassword = "", ""
	if err := je.apply(t, b); err != nil {
		t.Fatal(err)
	}
	je.addSnapshots("j1", "d1", []int64{1, 1797640541})
	return je
}

var restoreN = 0

func (je *jobEnv) restore(t *testing.T, req bundle.RestoreRequest, cancel chan struct{}) *bundle.Restore {
	t.Helper()
	restoreN++
	req.ID = bundle.NewRestoreID(time.Date(2026, 12, 1, 10, 0, restoreN, 0, time.UTC), "abc123")
	if req.JobID == "" {
		req.JobID, req.DestinationID, req.Snapshot, req.Archive = "j1", "d1", 1797640541, "a0"
	}
	raw, _ := json.Marshal(req)
	je.out.Reset()
	if err := RestoreStart(je.Env, bytes.NewReader(raw)); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !strings.Contains(je.callLog(), "systemd-run --quiet --collect --unit=pbcm-restore-"+req.ID+".service "+Path+" restore-run "+req.ID) {
		t.Fatalf("not started with systemd-run:\n%s", je.callLog())
	}
	if cancel == nil {
		cancel = make(chan struct{})
	}
	if err := RestoreRun(je.Env, req.ID, cancel); err != nil {
		t.Fatal(err)
	}
	rs, err := je.loadRestore(req.ID)
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func read(t *testing.T, p string) string {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		return "(missing)"
	}
	return strings.TrimSpace(string(raw))
}

func TestRestoreKeepsOrReplacesExistingFiles(t *testing.T) {
	je := newRestoreEnv(t, "/srv/media")
	media := je.path("/srv/media")
	os.MkdirAll(filepath.Join(media, "Docs"), 0o755)
	os.WriteFile(filepath.Join(media, "Docs/a.txt"), []byte("mine"), 0o644)

	// Kept: a.txt exists, b.txt and the folder don't.
	rs := je.restore(t, bundle.RestoreRequest{Paths: []string{"/Docs/a.txt", "/Docs/b.txt", "/Films/dir1"}}, nil)
	if rs.Status != bundle.Success || rs.Target != "/srv/media" || rs.Restored != 3 || rs.Skipped != 1 {
		t.Fatalf("restore: %+v", rs)
	}
	if rs.Summary != "Restored 3 files to /srv/media. Kept 1 file that already existed." {
		t.Fatalf("summary: %q", rs.Summary)
	}
	if read(t, filepath.Join(media, "Docs/a.txt")) != "mine" || read(t, filepath.Join(media, "Docs/b.txt")) != "backup" ||
		read(t, filepath.Join(media, "Films/dir1/two.txt")) != "backup" {
		t.Fatal("files not merged as expected")
	}
	if left, _ := filepath.Glob(filepath.Join(media, stagingPrefix+"*")); len(left) != 0 {
		t.Fatalf("staging folder left behind: %v", left)
	}

	// Replaced.
	os.WriteFile(filepath.Join(media, "Films/dir1/one.txt"), []byte("mine"), 0o644)
	rs = je.restore(t, bundle.RestoreRequest{Paths: []string{"/Docs/a.txt", "/Films/dir1"}, Overwrite: true}, nil)
	if rs.Status != bundle.Success || rs.Restored != 3 || rs.Skipped != 0 {
		t.Fatalf("overwrite: %+v", rs)
	}
	if read(t, filepath.Join(media, "Docs/a.txt")) != "backup" || read(t, filepath.Join(media, "Films/dir1/one.txt")) != "backup" {
		t.Fatal("files not replaced")
	}

	// A folder where the backup has a file is never replaced.
	os.RemoveAll(filepath.Join(media, "Docs/a.txt"))
	os.MkdirAll(filepath.Join(media, "Docs/a.txt"), 0o755)
	rs = je.restore(t, bundle.RestoreRequest{Paths: []string{"/Docs/a.txt"}, Overwrite: true}, nil)
	if rs.Status != bundle.Success || rs.Skipped != 1 || !strings.Contains(read(t, filepath.Join(je.restoreDir(rs.ID), "log")), "it's a folder now but a file in the backup") {
		t.Fatalf("type change: %+v", rs)
	}
}

func TestRestoreToAnotherFolderAndEverything(t *testing.T) {
	je := newRestoreEnv(t, "/srv/media")
	rs := je.restore(t, bundle.RestoreRequest{Paths: []string{"/"}, Folder: "/root/restored/"}, nil)
	if rs.Status != bundle.Success || rs.Target != "/root/restored" || read(t, je.path("/root/restored/all.txt")) != "backup" {
		t.Fatalf("everything: %+v", rs)
	}
	log := read(t, filepath.Join(je.restoreDir(rs.ID), "log"))
	if strings.Contains(log, "--pattern") || !strings.Contains(log, "restore host/nas/2026-12-19T00:35:41Z a0.pxar") ||
		!strings.Contains(log, "secret=secret-one") {
		t.Fatalf("command:\n%s", log)
	}
	// Special characters are matched literally.
	rs = je.restore(t, bundle.RestoreRequest{Paths: []string{"/a*b [1].txt"}, Folder: "/root/odd"}, nil)
	if !strings.Contains(read(t, filepath.Join(je.restoreDir(rs.ID), "log")), `--pattern /a\*b \[1\].txt`) ||
		read(t, je.path("/root/odd/a*b [1].txt")) != "backup" {
		t.Fatalf("pattern escaping: %+v", rs)
	}
}

func TestRestoreFailsAndCancelsCleanly(t *testing.T) {
	je := newRestoreEnv(t, "/srv/fail")
	rs := je.restore(t, bundle.RestoreRequest{Paths: []string{"/x"}}, nil)
	if rs.Status != bundle.Failed || !strings.Contains(rs.Summary, "Nothing was changed.") || !strings.Contains(rs.Summary, "archive not found") {
		t.Fatalf("failure: %+v", rs)
	}
	if left, _ := filepath.Glob(je.path("/srv/fail/" + stagingPrefix + "*")); len(left) != 0 {
		t.Fatal("staging folder left behind")
	}

	je = newRestoreEnv(t, "/srv/slow")
	cancel := make(chan struct{})
	time.AfterFunc(300*time.Millisecond, func() { close(cancel) })
	rs = je.restore(t, bundle.RestoreRequest{Paths: []string{"/x"}}, cancel)
	if rs.Status != bundle.Cancelled || read(t, je.path("/srv/slow/x")) != "(missing)" {
		t.Fatalf("cancel: %+v", rs)
	}
}

func TestRestoreStartRefusesBadRequests(t *testing.T) {
	je := newRestoreEnv(t, "/srv/media")
	good := bundle.RestoreRequest{ID: bundle.NewRestoreID(time.Now(), "abcdef"), JobID: "j1", DestinationID: "d1", Snapshot: 1, Archive: "a0", Paths: []string{"/x"}}
	for name, mod := range map[string]func(*bundle.RestoreRequest){
		"dotdot":       func(r *bundle.RestoreRequest) { r.Paths = []string{"/a/../../etc"} },
		"relative":     func(r *bundle.RestoreRequest) { r.Paths = []string{"x"} },
		"no paths":     func(r *bundle.RestoreRequest) { r.Paths = nil },
		"folder":       func(r *bundle.RestoreRequest) { r.Folder = "relative" },
		"archive":      func(r *bundle.RestoreRequest) { r.Archive = "zz" },
		"destination":  func(r *bundle.RestoreRequest) { r.DestinationID = "d9" },
		"other job's":  func(r *bundle.RestoreRequest) { r.JobID, r.DestinationID = "j2", "d2" },
		"id":           func(r *bundle.RestoreRequest) { r.ID = "../x" },
		"unknown job":  func(r *bundle.RestoreRequest) { r.JobID = "j9" },
		"no snapshot":  func(r *bundle.RestoreRequest) { r.Snapshot = 0 },
		"newline path": func(r *bundle.RestoreRequest) { r.Paths = []string{"/a\nb"} },
	} {
		req := good
		req.Paths = append([]string{}, good.Paths...)
		mod(&req)
		raw, _ := json.Marshal(req)
		if err := RestoreStart(je.Env, bytes.NewReader(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRestoreStatusMarksInterrupted(t *testing.T) {
	je := newRestoreEnv(t, "/srv/media")
	req := bundle.RestoreRequest{ID: bundle.NewRestoreID(time.Now(), "abcdef"), JobID: "j1", DestinationID: "d1", Snapshot: 1, Archive: "a0", Paths: []string{"/x"}}
	raw, _ := json.Marshal(req)
	if err := RestoreStart(je.Env, bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	je.out.Reset()
	if err := RestoreStatus(je.Env, req.ID, 0); err != nil {
		t.Fatal(err)
	}
	var st bundle.RestoreStatus
	json.Unmarshal(je.out.Bytes(), &st)
	if st.Restore.Status != bundle.Failed || !strings.HasPrefix(st.Restore.Summary, "Interrupted") || !st.Log.Done {
		t.Fatalf("status: %+v", st)
	}
	if err := RestoreCancel(je.Env, req.ID); err == nil {
		t.Fatal("cancelled a restore that isn't running")
	}
}

func TestRestorePattern(t *testing.T) {
	for in, want := range map[string]string{
		"/Docs/a.txt":        "/Docs/a.txt",
		"/a*b?[c]":           `/a\*b\?\[c\]`,
		`/back\slash`:        `/back\\slash`,
		"/Film One (2001)/x": "/Film One (2001)/x",
	} {
		if got := bundle.RestorePattern(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestRestoreOnlyOwnBackups(t *testing.T) {
	je := newRestoreEnv(t, "/srv/media")
	start := func(snapshot int64) error {
		req := bundle.RestoreRequest{ID: bundle.NewRestoreID(time.Unix(snapshot, 0), "abcdef"), JobID: "j1", DestinationID: "d1",
			Snapshot: snapshot, Archive: "a0", Paths: []string{"/x"}}
		raw, _ := json.Marshal(req)
		return RestoreStart(je.Env, bytes.NewReader(raw))
	}
	// Not made by this client: refused.
	if err := start(1790000000); err == nil || !strings.Contains(err.Error(), "only restore backups it made itself") {
		t.Fatalf("someone else's backup: %v", err)
	}
	// Found in a successful run's log (backups from before the list was
	// kept), then remembered.
	run := &bundle.Run{ID: "20260921T141320-aaaaaa", JobID: "j1", DestinationID: "d1", Status: bundle.Success}
	os.MkdirAll(je.runDir(run.ID), 0o700)
	os.WriteFile(filepath.Join(je.runDir(run.ID), "log"), []byte("[x] Command: ...\nStarting backup: host/nas/2026-09-21T14:13:20Z    \nStarting backup: host/other/2026-09-21T14:13:21Z\n"), 0o600)
	je.saveRun(run)
	if err := start(1790000000); err != nil {
		t.Fatalf("own backup from the run log: %v", err)
	}
	if err := start(1790000001); err == nil {
		t.Fatal("a backup of another backup ID was accepted")
	}
	if got := je.loadSnapshots("j1", "d1"); !slices.Contains(got, 1790000000) {
		t.Fatalf("not remembered: %v", got)
	}
	// Backups record their snapshot.
	if snapshotsIn("Starting backup: host/nas/2026-09-21T14:13:20Z\nStarting backup: host/x/2026-09-21T14:13:20Z", "nas")[0] != 1790000000 {
		t.Fatal("parsing the snapshot")
	}
}
