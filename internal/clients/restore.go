package clients

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bradyloveland/pbcmanager/internal/bundle"
	"github.com/bradyloveland/pbcmanager/internal/store"
)

// oldRunner explains an error from a pbcm-runner that predates restores.
func oldRunner(err error) error {
	if err != nil && strings.Contains(err.Error(), "unknown command") {
		return errors.New("this client's pbcm-runner is older than the server and can't restore yet. " +
			"The server updates it automatically within a few minutes; try again then, or use Repair on the client's page")
	}
	return err
}

// StartRestore asks a job's client to restore files from one of its backups,
// and records the restore. Settings the client doesn't have yet are sent
// first.
func (m *Manager) StartRestore(ctx context.Context, req bundle.RestoreRequest) (*store.Restore, error) {
	j, c, err := m.jobClient(req.JobID)
	if err != nil {
		return nil, err
	}
	d, err := m.store.GetDestination(req.DestinationID)
	if err != nil {
		return nil, &InputError{"That destination doesn't exist anymore."}
	}
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	req.ID = bundle.NewRestoreID(time.Now(), hex.EncodeToString(b))
	if err := req.Check(); err != nil {
		return nil, &InputError{capital(err.Error()) + "."}
	}
	if m.Pending(c) {
		if err := m.Apply(ctx, c.ID); err != nil {
			return nil, fmt.Errorf("couldn't send the latest settings to %s first: %w", c.Name, err)
		}
	}
	raw, _ := json.Marshal(req)
	out, err := m.runnerCommandInput(ctx, c, bytes.NewReader(raw), "restore-start")
	if err != nil {
		return nil, oldRunner(err)
	}
	var rs bundle.Restore
	if err := json.Unmarshal([]byte(out), &rs); err != nil || rs.ID != req.ID {
		return nil, errors.New("pbcm-runner sent an unexpected reply")
	}
	r := &store.Restore{Restore: rs, ClientID: c.ID, JobName: j.Name, DestinationName: d.Name}
	if err := m.store.SaveRestore(r); err != nil {
		return nil, err
	}
	m.wake(c.ID)
	return r, nil
}

func capital(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// RefreshRestore asks the client how a running restore is going, and saves
// the answer with its log. A finished restore is returned as saved.
func (m *Manager) RefreshRestore(ctx context.Context, id string) (*store.Restore, error) {
	r, err := m.store.GetRestore(id)
	if err != nil || r.Status != bundle.Running {
		return r, err
	}
	c, err := m.store.GetClient(r.ClientID)
	if err != nil {
		// The client was removed while restoring.
		r.Status, r.Ended, r.Summary = bundle.Failed, time.Now().Unix(), "The client was removed before the restore finished."
		return r, m.store.SaveRestore(r)
	}
	out, err := m.runnerCommand(ctx, c, "restore-status", r.ID, "0")
	if err != nil {
		return r, err
	}
	var st bundle.RestoreStatus
	if err := json.Unmarshal([]byte(out), &st); err != nil || st.Restore.ID != r.ID {
		return r, errors.New("pbcm-runner sent an unexpected reply")
	}
	r.Restore, r.Log = st.Restore, st.Log.Text
	return r, m.store.SaveRestore(r)
}

// CancelRestore stops a running restore.
func (m *Manager) CancelRestore(ctx context.Context, id string) error {
	r, err := m.store.GetRestore(id)
	if err != nil {
		return err
	}
	c, err := m.store.GetClient(r.ClientID)
	if err != nil {
		return err
	}
	_, err = m.runnerCommand(ctx, c, "restore-cancel", r.ID)
	return err
}

// syncRestores refreshes a client's running restores, and reports whether
// any are still running.
func (m *Manager) syncRestores(ctx context.Context, clientID string) bool {
	running, _ := m.store.ListRestores("", true, 0)
	busy := false
	for _, r := range running {
		if r.ClientID != clientID {
			continue
		}
		if r, err := m.RefreshRestore(ctx, r.ID); err == nil && r.Status == bundle.Running {
			busy = true
		}
	}
	return busy
}
