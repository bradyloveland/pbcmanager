package backups

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bradyloveland/pbcmanager/internal/bundle"
	"github.com/bradyloveland/pbcmanager/internal/store"
)

// Browsing and downloading files from a backup use PBS's own API (the same
// calls as its web interface's File Restore), so only the folders looked at
// are read, not the whole backup.

// FileEntry is one file or folder in a backup.
type FileEntry struct {
	Name string `json:"name"`
	// Path is inside the archive, starting with "/".
	Path  string `json:"path"`
	Type  string `json:"type"` // dir, file, link or other
	Size  *int64 `json:"size"`
	Mtime int64  `json:"mtime"`
}

// Archive is one job folder's archive in a snapshot.
type Archive struct {
	Name string // as in the job: media
	// Split is a backup made with metadata or data change detection: the
	// archive is media.mpxar.didx plus media.ppxar.didx, with no catalog.
	Split bool
}

// ArchiveIn finds a job folder's archive among a snapshot's files.
func ArchiveIn(files []string, name string) (Archive, bool) {
	for _, f := range files {
		switch f {
		case name + ".pxar.didx":
			return Archive{Name: name}, true
		case name + ".mpxar.didx":
			return Archive{Name: name, Split: true}, true
		}
	}
	return Archive{}, false
}

// ErrEncrypted means PBS can't read a backup's files because they're
// encrypted with a key only the client has.
var ErrEncrypted = errors.New("this backup is encrypted with a key that only the client has, so the server can't list or download its files. " +
	"You can still restore whole folders to the client")

// FileRef is a path in one snapshot's archive.
type FileRef struct {
	BackupID string
	Time     int64
	Archive  Archive
	Path     string // inside the archive, "/" for its top
}

func (f FileRef) query(d *store.Destination) url.Values {
	q := url.Values{"backup-type": {"host"}, "backup-id": {f.BackupID}, "backup-time": {strconv.FormatInt(f.Time, 10)}}
	p := f.Path
	if f.Archive.Split {
		q.Set("archive-name", f.Archive.Name+".mpxar.didx")
	} else {
		p = "/" + f.Archive.Name + ".pxar.didx" + strings.TrimSuffix(p, "/")
	}
	q.Set("filepath", base64.StdEncoding.EncodeToString([]byte(p)))
	if d.Namespace != "" {
		q.Set("ns", d.Namespace)
	}
	return q
}

// apiClient is an HTTP client for a destination's PBS: it trusts the pinned
// certificate fingerprint if there is one, and the system's CAs otherwise.
func apiClient(d *store.Destination, timeout time.Duration) *http.Client {
	tr := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
		TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: timeout}
	if fp := strings.ToLower(strings.ReplaceAll(d.Fingerprint, ":", "")); fp != "" {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, // checked below, against the pinned fingerprint
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("the PBS server sent no certificate")
				}
				sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
				if hex.EncodeToString(sum[:]) != fp {
					return errors.New("the PBS server's certificate fingerprint doesn't match the destination's. Check the fingerprint in the destination's settings")
				}
				return nil
			}}
	}
	return &http.Client{Transport: tr}
}

func (p *PBS) baseURL(d *store.Destination) string {
	host := d.Host
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return "https://" + host + ":" + strconv.Itoa(d.Port) + "/api2/json"
}

// authorize adds the destination's credentials to a request: an API token
// header, or for a password a ticket from PBS.
func (p *PBS) authorize(ctx context.Context, c *http.Client, d *store.Destination, req *http.Request) error {
	if d.TokenName != "" {
		req.Header.Set("Authorization", "PBSAPIToken="+d.Username+"!"+d.TokenName+":"+d.Secret)
		return nil
	}
	form := url.Values{"username": {d.Username}, "password": {d.Secret}}
	treq, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL(d)+"/access/ticket", strings.NewReader(form.Encode()))
	treq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := c.Do(treq)
	if err != nil {
		return connErr(err)
	}
	defer res.Body.Close()
	var out struct {
		Data struct {
			Ticket string `json:"ticket"`
		} `json:"data"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&out) != nil || out.Data.Ticket == "" {
		return errors.New("the PBS server refused the destination's user name or password")
	}
	req.AddCookie(&http.Cookie{Name: "PBSAuthCookie", Value: out.Data.Ticket})
	return nil
}

func connErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("the PBS server didn't answer in time")
	}
	return fmt.Errorf("couldn't reach the PBS server: %v", err)
}

// get calls PBS and returns the response, or an error from its reply.
func (p *PBS) get(ctx context.Context, d *store.Destination, path string, q url.Values, timeout time.Duration) (*http.Response, error) {
	c := apiClient(d, timeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL(d)+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if err := p.authorize(ctx, c, d, req); err != nil {
		return nil, err
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, connErr(err)
	}
	if res.StatusCode == http.StatusOK {
		return res, nil
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	msg := strings.TrimSpace(string(raw))
	var j struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &j) == nil && j.Message != "" {
		msg = j.Message
	}
	low := strings.ToLower(msg)
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return nil, errors.New("the PBS server refused the destination's credentials")
	case res.StatusCode == http.StatusForbidden || strings.Contains(low, "permission check failed"):
		return nil, errors.New("the destination's PBS user or token isn't allowed to read this backup. It needs the DatastoreReader role, or DatastoreBackup and to own the backup")
	case strings.Contains(low, "encrypt"):
		return nil, ErrEncrypted
	case strings.Contains(low, "no such file") || strings.Contains(low, "not found") || strings.Contains(low, "lookup failed"):
		return nil, errors.New("that file or folder isn't in this backup")
	}
	if msg == "" {
		msg = res.Status
	}
	return nil, errors.New("the PBS server said: " + bundle.SummarizeError(msg))
}

// ListFiles lists a folder in a backup, folders first.
func (p *PBS) ListFiles(ctx context.Context, d *store.Destination, f FileRef) ([]FileEntry, error) {
	res, err := p.get(ctx, d, "/admin/datastore/"+url.PathEscape(d.Datastore)+"/catalog", f.query(d), 60*time.Second)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var out struct {
		Data []struct {
			Text  string `json:"text"`
			Type  string `json:"type"`
			Size  *int64 `json:"size"`
			Mtime int64  `json:"mtime"`
		} `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return nil, errors.New("the PBS server sent an unexpected reply")
	}
	base := strings.TrimSuffix(f.Path, "/")
	entries := make([]FileEntry, 0, len(out.Data))
	for _, e := range out.Data {
		t := "other"
		switch e.Type {
		case "d":
			t = "dir"
		case "f", "h":
			t = "file"
		case "l":
			t = "link"
		}
		entries = append(entries, FileEntry{Name: e.Text, Path: base + "/" + e.Text, Type: t, Size: e.Size, Mtime: e.Mtime})
	}
	sort.Slice(entries, func(i, j int) bool {
		if (entries[i].Type == "dir") != (entries[j].Type == "dir") {
			return entries[i].Type == "dir"
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	return entries, nil
}

// Download streams a file from a backup, or a folder as a zip file, to w.
// It calls header first, once PBS has answered, so errors can still be
// reported normally until then.
func (p *PBS) Download(ctx context.Context, d *store.Destination, f FileRef, header func(), w io.Writer) error {
	// No overall timeout: a large folder takes as long as it takes.
	res, err := p.get(ctx, d, "/admin/datastore/"+url.PathEscape(d.Datastore)+"/pxar-file-download", f.query(d), 5*time.Minute)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	header()
	_, err = io.Copy(w, res.Body)
	return err
}
