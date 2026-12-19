package server

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bradyloveland/pbcmanager/internal/clients/clienttest"
)

// fakePBSAPI answers PBS's catalog and file download calls for host/<id>
// at time 1790000000: a split archive "media" holding /Docs/a.txt.
func fakePBSAPI(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "PBSAPIToken=nas@pbs!nas:token-secret" {
			http.Error(w, "authentication failed", http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		raw, _ := base64.StdEncoding.DecodeString(q.Get("filepath"))
		fp := string(raw)
		if q.Get("archive-name") != "media.mpxar.didx" || q.Get("backup-time") != "1790000000" || q.Get("ns") != "clients/nas" {
			http.Error(w, "unable to read dynamic index: No such file or directory", http.StatusBadRequest)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/admin/datastore/store/catalog") && fp == "/":
			fmt.Fprint(w, `{"data":[{"filepath":"L0RvY3M=","leaf":false,"text":"Docs","type":"d"},{"text":"z.txt","type":"f","size":3,"mtime":5}]}`)
		case strings.HasSuffix(r.URL.Path, "/admin/datastore/store/catalog") && fp == "/Docs":
			fmt.Fprint(w, `{"data":[{"text":"a.txt","type":"f","size":6,"mtime":1790000000}]}`)
		case strings.HasSuffix(r.URL.Path, "/pxar-file-download") && fp == "/Docs/a.txt":
			fmt.Fprint(w, "hello\n")
		default:
			http.Error(w, "lookup failed - error opening "+strconv.Quote(fp), http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(srv.Certificate().Raw)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02x", b)
	}
	return srv, strings.Join(parts, ":")
}

func TestRestoreFromTheWebUI(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "pbc")
	os.WriteFile(bin, []byte(fakePBS), 0o755)
	t.Setenv("PBCM_CLIENT", bin)
	pbs, fp := fakePBSAPI(t)
	u, _ := url.Parse(pbs.URL)
	port, _ := strconv.Atoi(u.Port())

	e := newEnv(t, nil, true)
	c := e.client()
	c.login()
	host := clienttest.New(t)
	clientID := addClient(t, c, host)
	host.Mkdir("/srv/media/Docs")
	host.WriteFile("/srv/media/Docs/a.txt", "mine")

	r := c.post("/api/destinations", map[string]any{"name": "Home PBS", "host": "127.0.0.1", "port": port, "datastore": "store",
		"username": "nas@pbs", "token_name": "nas", "secret": "token-secret", "namespace": "clients/nas", "fingerprint": fp})
	expect(t, r, 200, "")
	destID := r.data["destination"].(map[string]any)["id"].(string)
	r = c.post("/api/jobs", map[string]any{"client_id": clientID, "name": "media", "shares": []map[string]any{{"path": "/srv/media", "archive": "media"}},
		"schedule": map[string]any{"type": "manual"}, "destinations": []string{destID}})
	expect(t, r, 200, "")
	jobID := r.data["job"].(map[string]any)["id"].(string)

	// Browse: folders first, with paths inside the archive.
	q := "?destination=" + destID + "&time=1790000000&archive=media&split=1"
	r = c.get("/api/jobs/" + jobID + "/files" + q + "&path=/")
	expect(t, r, 200, `{"name":"Docs","path":"/Docs","type":"dir"`)
	if !strings.Contains(r.body, `"path":"/z.txt","type":"file","size":3`) {
		t.Fatalf("listing: %s", r.body)
	}
	expect(t, c.get("/api/jobs/"+jobID+"/files"+q+"&path=/Docs"), 200, `"path":"/Docs/a.txt"`)
	expect(t, c.get("/api/jobs/"+jobID+"/files"+q+"&path=/Nope"), 502, "isn't in this backup")
	expect(t, c.get("/api/jobs/"+jobID+"/files"+q+"&path=/a/../../etc"), 400, "can't contain")
	expect(t, c.get("/api/jobs/"+jobID+"/files?destination="+destID+"&time=1790000000&archive=other"), 400, "doesn't back up a folder saved as other")
	expect(t, c.get("/api/jobs/"+jobID+"/files?destination=zzz&time=1790000000&archive=media"), 400, "doesn't back up to that destination")

	// Download a file.
	r = c.get("/api/jobs/" + jobID + "/download" + q + "&path=/Docs/a.txt")
	if r.status != 200 || r.body != "hello\n" || !strings.Contains(r.header.Get("Content-Disposition"), `filename=a.txt`) {
		t.Fatalf("download: %d %q %v", r.status, r.body, r.header)
	}
	expect(t, c.get("/api/jobs/"+jobID+"/download"+q+"&path=/Nope"), 502, "isn't in this backup")
	// Signed out: no files.
	anon := e.client()
	expect(t, anon.get("/api/jobs/"+jobID+"/download"+q+"&path=/Docs/a.txt"), 401, "Sign in")

	// Only backups the client made can be restored: this one isn't yet.
	restore := map[string]any{"destination_id": destID, "snapshot": 1790000000, "archive": "media", "paths": []string{"/Docs/a.txt", "/Docs/new.txt"}}
	expect(t, c.post("/api/jobs/"+jobID+"/restore", restore), 502, "only restore backups it made itself")
	t.Setenv("PBCM_FAKE_SNAPSHOT", "2026-09-21T14:13:20Z") // 1790000000
	expect(t, c.post("/api/jobs/"+jobID+"/run", nil), 200, "")
	waitFor(t, "the backup", 15*time.Second, func() bool {
		runs := c.get("/api/runs?job=" + jobID).data["runs"].([]any)
		return len(runs) > 0 && runs[0].(map[string]any)["run"].(map[string]any)["status"] == "success"
	})

	// Restore to the original place, keeping files that exist.
	expect(t, c.post("/api/jobs/"+jobID+"/restore", map[string]any{"destination_id": destID, "snapshot": 1790000000, "archive": "media", "paths": []string{}}),
		400, "Pick at least one file")
	r = c.post("/api/jobs/"+jobID+"/restore", restore)
	expect(t, r, 200, `"status":"running"`)
	id := r.data["restore"].(map[string]any)["restore"].(map[string]any)["id"].(string)
	var got map[string]any
	waitFor(t, "the restore", 15*time.Second, func() bool {
		got = c.get("/api/restores/" + id).data
		return got["restore"].(map[string]any)["status"] != "running"
	})
	rs := got["restore"].(map[string]any)
	if rs["status"] != "success" || rs["target"] != "/srv/media" || rs["restored"] != 1.0 || rs["skipped"] != 1.0 {
		t.Fatalf("restore: %v", got)
	}
	if !strings.Contains(got["log"].(string), "--pattern /Docs/new.txt") || !strings.Contains(got["log"].(string), "ns=clients/nas") {
		t.Fatalf("log: %v", got["log"])
	}
	if b, _ := os.ReadFile(host.Path("/srv/media/Docs/a.txt")); string(b) != "mine" {
		t.Fatal("an existing file was replaced")
	}
	if b, _ := os.ReadFile(host.Path("/srv/media/Docs/new.txt")); strings.TrimSpace(string(b)) != "restored" {
		t.Fatal("a missing file wasn't restored")
	}

	// Overwrite, into another folder.
	restore["overwrite"], restore["folder"] = true, "/root/restored"
	host.WriteFile("/root/restored/Docs/a.txt", "old")
	r = c.post("/api/jobs/"+jobID+"/restore", restore)
	expect(t, r, 200, "")
	id2 := r.data["restore"].(map[string]any)["restore"].(map[string]any)["id"].(string)
	waitFor(t, "the second restore", 15*time.Second, func() bool {
		return c.get("/api/restores/" + id2).data["restore"].(map[string]any)["status"] == "success"
	})
	if b, _ := os.ReadFile(host.Path("/root/restored/Docs/a.txt")); strings.TrimSpace(string(b)) != "restored" {
		t.Fatal("overwrite didn't replace the file")
	}

	// History, newest first.
	r = c.get("/api/restores?job=" + jobID)
	list := r.data["restores"].([]any)
	if len(list) != 2 || list[0].(map[string]any)["restore"].(map[string]any)["id"] != id2 || list[0].(map[string]any)["client_name"] != "NAS" {
		t.Fatalf("history: %s", r.body)
	}
	expect(t, c.post("/api/restores/"+id2+"/cancel", nil), 502, "isn't running")
	expect(t, c.get("/api/restores/r20260101-000000-abcdef"), 404, "isn't kept")

	// Encrypted on the client: the server can't read the files, but whole
	// folders can still be restored.
	jb, _ := e.st.GetJob(jobID)
	jb.Keyfile = "/root/key.json"
	if err := e.st.SaveJob(jb); err != nil {
		t.Fatal(err)
	}
	expect(t, c.get("/api/jobs/"+jobID+"/files"+q+"&path=/"), 200, `"encrypted":true`)
	expect(t, c.get("/api/jobs/"+jobID+"/download"+q+"&path=/Docs/a.txt"), 400, "encrypted with a key that only the client has")
}
