package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/bradyloveland/pbcmanager/internal/bundle"
)

// RestoresDir holds restores on a client: request, result and log.
const RestoresDir = StateDir + "/restores"

// keepRestores is how many finished restores a client keeps.
const keepRestores = 50

// stagingPrefix names the folder a restore is first unpacked into, inside
// the folder being restored to (so moving files into place is a rename).
const stagingPrefix = ".pbcm-restore-"

func (e *Env) restoreDir(id string) string { return e.path(filepath.Join(RestoresDir, id)) }

func restoreUnit(id string) string { return "pbcm-restore-" + id + ".service" }

func (e *Env) loadRestore(id string) (*bundle.Restore, error) {
	if !bundle.RestoreIDRE.MatchString(id) {
		return nil, &UsageError{"invalid restore ID"}
	}
	raw, err := os.ReadFile(filepath.Join(e.restoreDir(id), "result.json"))
	if err != nil {
		return nil, errors.New("that restore isn't on this client any more")
	}
	var r bundle.Restore
	return &r, json.Unmarshal(raw, &r)
}

func (e *Env) saveRestore(r *bundle.Restore) error {
	data, _ := json.Marshal(r)
	return writeAtomic(filepath.Join(e.restoreDir(r.ID), "result.json"), data, 0o600)
}

// restoreParts finds what a restore needs in the stored settings.
func (e *Env) restoreParts(req *bundle.RestoreRequest) (*bundle.Job, bundle.Destination, bundle.Share, error) {
	job, st, err := e.findJob(req.JobID)
	if err != nil {
		return nil, bundle.Destination{}, bundle.Share{}, err
	}
	var share bundle.Share
	for _, s := range job.Shares {
		if s.Archive == req.Archive {
			share = s
		}
	}
	if share.Path == "" {
		return nil, bundle.Destination{}, bundle.Share{}, fmt.Errorf("the job %s doesn't back up a folder saved as %s.pxar", job.Name, req.Archive)
	}
	for _, d := range st.Bundle.Destinations {
		if d.ID == req.DestinationID {
			for _, id := range job.Destinations {
				if id == d.ID {
					return job, d, share, nil
				}
			}
		}
	}
	return nil, bundle.Destination{}, bundle.Share{}, fmt.Errorf("the job %s doesn't back up to that destination; send the settings again from the server", job.Name)
}

// RestoreStart checks a restore request read from r and starts it in the
// background.
func RestoreStart(env *Env, r io.Reader) error {
	var req bundle.RestoreRequest
	if err := json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(&req); err != nil {
		return &UsageError{"the restore request isn't valid"}
	}
	if err := req.Check(); err != nil {
		return &UsageError{err.Error()}
	}
	job, _, share, err := env.restoreParts(&req)
	if err != nil {
		return err
	}
	if !env.ownSnapshot(job, req.DestinationID, req.Snapshot) {
		return errors.New("this client can only restore backups it made itself, and it has no record of making this one. " +
			"It may be older than the client's run history, or made another way. Download the files instead, " +
			"or restore them with the PBS web interface or proxmox-backup-client")
	}
	if _, err := os.Stat(env.restoreDir(req.ID)); err == nil {
		return errors.New("a restore with that ID already exists")
	}
	if err := os.MkdirAll(env.restoreDir(req.ID), 0o700); err != nil {
		return err
	}
	target := req.Folder
	if target == "" {
		target = share.Path
	}
	rs := &bundle.Restore{RestoreRequest: req, Status: bundle.Running, Target: target, Started: env.now().Unix()}
	if err := env.saveRestore(rs); err != nil {
		return err
	}
	env.pruneRestores()
	if out, err := env.Exec("systemd-run", "--quiet", "--collect", "--unit="+restoreUnit(req.ID), Path, "restore-run", req.ID); err != nil {
		rs.Status, rs.Ended = bundle.Failed, env.now().Unix()
		rs.Summary = "Couldn't start the restore: " + strings.TrimSpace(out)
		env.saveRestore(rs)
		return errors.New(rs.Summary)
	}
	return json.NewEncoder(env.Stdout).Encode(rs)
}

// RestoreCommand is the proxmox-backup-client command line for a restore
// into dest.
func RestoreCommand(client string, job *bundle.Job, req *bundle.RestoreRequest, dest string) []string {
	cmd := []string{client, "restore", bundle.SnapshotPath(job.BackupID, req.Snapshot), req.Archive + ".pxar", dest,
		"--allow-existing-dirs", "true"}
	all := false
	for _, p := range req.Paths {
		all = all || p == "/"
	}
	if !all {
		for _, p := range req.Paths {
			cmd = append(cmd, "--pattern", bundle.RestorePattern(p))
		}
	}
	if job.Keyfile != "" {
		cmd = append(cmd, "--keyfile", job.Keyfile)
	}
	return cmd
}

// RestoreRun does a restore. It's what the background unit runs. The backup
// is unpacked into a folder next to the files, then moved into place, so
// files that already exist can be kept or replaced one by one, and a failed
// or cancelled restore leaves nothing half-written.
func RestoreRun(env *Env, id string, cancel <-chan struct{}) error {
	rs, err := env.loadRestore(id)
	if err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(env.restoreDir(id), "log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	note := func(format string, a ...any) {
		fmt.Fprintf(logf, "[%s] %s\n", env.now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, a...))
	}
	finish := func(status, summary string) error {
		note("%s", summary)
		rs.Status, rs.Summary, rs.Ended = status, summary, env.now().Unix()
		return env.saveRestore(rs)
	}
	job, d, _, err := env.restoreParts(&rs.RestoreRequest)
	if err != nil {
		return finish(bundle.Failed, capital(err.Error())+".")
	}
	client, penv, cleanup, err := env.pbsEnv(job, d, id)
	if err != nil {
		return finish(bundle.Failed, capital(err.Error())+".")
	}
	defer cleanup()

	target := env.path(rs.Target)
	if st, err := os.Stat(target); err == nil && !st.IsDir() {
		return finish(bundle.Failed, rs.Target+" is a file, not a folder.")
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return finish(bundle.Failed, "Couldn't create "+rs.Target+": "+err.Error())
	}
	staging := filepath.Join(target, stagingPrefix+id)
	defer os.RemoveAll(staging)

	args := RestoreCommand(client, job, &rs.RestoreRequest, staging)
	note("Restoring %s from the backup of %s (%s) to %s", plural(len(rs.Paths), "item"), job.Name,
		time.Unix(rs.Snapshot, 0).Format("2006-01-02 15:04"), rs.Target)
	for _, p := range rs.Paths {
		note("  %s", p)
	}
	if rs.Overwrite {
		note("Files that already exist will be replaced.")
	} else {
		note("Files that already exist will be kept.")
	}
	note("Command: %s", strings.Join(args, " "))
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env, cmd.Stdout, cmd.Stderr = penv, logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return finish(bundle.Failed, "Couldn't start proxmox-backup-client: "+err.Error())
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-cancel:
		note("Stopping: the restore was cancelled.")
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		}
		return finish(bundle.Cancelled, "Cancelled. Nothing was changed.")
	}
	if err != nil {
		logf.Sync()
		return finish(bundle.Failed, "Nothing was changed. "+bundle.SummarizeError(tail(filepath.Join(env.restoreDir(id), "log"), 8000)))
	}
	m := &merger{overwrite: rs.Overwrite, note: note}
	m.merge(staging, target, "")
	rs.Restored, rs.Skipped = m.restored, m.skipped
	summary := fmt.Sprintf("Restored %s to %s.", plural(m.restored, "file"), rs.Target)
	if m.restored == 0 && m.skipped == 0 && m.failed == 0 {
		summary = "Nothing matched in the backup, so nothing was restored."
	}
	if m.skipped > 0 {
		summary += fmt.Sprintf(" Kept %s that already existed.", plural(m.skipped, "file"))
	}
	if m.failed > 0 {
		return finish(bundle.Failed, summary+fmt.Sprintf(" %s couldn't be put in place; see the log.", plural(m.failed, "item")))
	}
	return finish(bundle.Success, summary)
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// merger moves a restore's files from the staging folder into place.
type merger struct {
	overwrite                 bool
	note                      func(string, ...any)
	restored, skipped, failed int
}

func (m *merger) merge(src, dst, rel string) {
	entries, err := os.ReadDir(src)
	if err != nil {
		m.note("Couldn't read %s: %v", rel, err)
		m.failed++
		return
	}
	for _, e := range entries {
		s, d, r := filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), rel+"/"+e.Name()
		have, err := os.Lstat(d)
		if errors.Is(err, os.ErrNotExist) {
			n := countFiles(s)
			if err := os.Rename(s, d); err != nil {
				m.note("Couldn't put %s in place: %v", r, err)
				m.failed++
				continue
			}
			m.restored += n
			continue
		}
		if err != nil {
			m.note("Couldn't check %s: %v", r, err)
			m.failed++
			continue
		}
		srcDir := e.IsDir()
		switch {
		case srcDir && have.IsDir():
			m.merge(s, d, r)
		case !m.overwrite:
			m.skipped += countFiles(s)
		case srcDir != have.IsDir():
			m.note("Kept %s: it's a %s now but a %s in the backup.", r, kind(have.IsDir()), kind(srcDir))
			m.skipped += countFiles(s)
		default:
			if err := os.Rename(s, d); err != nil {
				m.note("Couldn't replace %s: %v", r, err)
				m.failed++
				continue
			}
			m.restored++
		}
	}
}

func kind(dir bool) string {
	if dir {
		return "folder"
	}
	return "file"
}

// countFiles counts what's in a restored entry, not counting folders.
func countFiles(p string) int {
	n := 0
	filepath.WalkDir(p, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// RestoreStatus reports a restore and part of its log. A restore still
// marked running whose unit has gone (the machine restarted) is recorded as
// failed.
func RestoreStatus(env *Env, id string, offset int64) error {
	rs, err := env.loadRestore(id)
	if err != nil {
		return err
	}
	if rs.Status == bundle.Running && !env.restoreActive(id) {
		rs.Status, rs.Ended = bundle.Failed, env.now().Unix()
		rs.Summary = "Interrupted: the machine restarted or the restore was stopped before it finished. Nothing was changed."
		os.RemoveAll(filepath.Join(env.path(rs.Target), stagingPrefix+id))
		_ = env.saveRestore(rs)
	}
	out := bundle.RestoreStatus{Restore: *rs, Log: bundle.LogChunk{Offset: offset, Done: rs.Status != bundle.Running}}
	if f, err := os.Open(filepath.Join(env.restoreDir(id), "log")); err == nil {
		defer f.Close()
		st, _ := f.Stat()
		out.Log.Size = st.Size()
		if offset < 0 || offset > st.Size() {
			offset = 0
		}
		f.Seek(offset, io.SeekStart)
		buf, _ := io.ReadAll(io.LimitReader(f, 512<<10))
		out.Log.Text = strings.ToValidUTF8(string(buf), "�")
		out.Log.Offset = offset + int64(len(buf))
	}
	return json.NewEncoder(env.Stdout).Encode(out)
}

func (e *Env) restoreActive(id string) bool {
	out, err := e.Exec("systemctl", "is-active", restoreUnit(id))
	s := strings.TrimSpace(out)
	return err == nil && (s == "active" || s == "activating" || s == "deactivating")
}

// RestoreCancel stops a running restore.
func RestoreCancel(env *Env, id string) error {
	rs, err := env.loadRestore(id)
	if err != nil {
		return err
	}
	if rs.Status != bundle.Running || !env.restoreActive(id) {
		return errors.New("that restore isn't running")
	}
	if out, err := env.Exec("systemctl", "stop", "--no-block", restoreUnit(id)); err != nil {
		return fmt.Errorf("couldn't stop the restore: %s", strings.TrimSpace(out))
	}
	fmt.Fprintln(env.Stdout, `{"cancelling":true}`)
	return nil
}

// pruneRestores keeps the newest finished restores.
func (e *Env) pruneRestores() {
	entries, _ := os.ReadDir(e.path(RestoresDir))
	var ids []string
	for _, en := range entries {
		if bundle.RestoreIDRE.MatchString(en.Name()) {
			ids = append(ids, en.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	for i, id := range ids {
		if i < keepRestores {
			continue
		}
		if r, err := e.loadRestore(id); err == nil && r.Status == bundle.Running {
			continue
		}
		os.RemoveAll(e.restoreDir(id))
	}
}
