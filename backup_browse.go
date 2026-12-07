package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"strings"
	"time"
)

// Browsing a snapshot: list one folder of a volume as it was when the snapshot
// was taken, and send one file, or one folder as an archive, to the controller.
//
// Nothing here writes anywhere: restic only reads the repository, and what it
// reads is confined to the one volume the request names (the snapshot is opened
// as <id>:/volumes/<volume>, so a path can never leave that volume).

const (
	maxBrowseEntries = 2000 // a folder with more is cut, and says so
	maxBrowsePath    = 1024
	downloadTimeout  = 6 * time.Hour
	maxErrorHeader   = 500
)

// downloadGate lets two downloads run at once on a host: each one reads a
// repository and holds a connection to the controller.
var downloadGate = make(chan struct{}, 2)

// browseEntry is one line of a folder listing.
type browseEntry struct {
	Name string `json:"name"`
	Type string `json:"type"` // dir, file, symlink or other
	Size int64  `json:"size,omitempty"`
	Time string `json:"mtime,omitempty"`
	Mode string `json:"mode,omitempty"`
}

type browseListing struct {
	Path      string        `json:"path"`
	Entries   []browseEntry `json:"entries"`
	Total     int           `json:"total"`
	Truncated bool          `json:"truncated,omitempty"`
}

// cleanBrowsePath turns what the controller sent into an absolute path inside
// the volume, or refuses it. "" is the volume's root.
func cleanBrowsePath(p string) (string, error) {
	if p == "" {
		return "/", nil
	}
	if len(p) > maxBrowsePath {
		return "", errors.New("the path is too long")
	}
	if !strings.HasPrefix(p, "/") {
		return "", errors.New("the path must start with /")
	}
	for _, r := range p {
		if r < ' ' || r == 0x7f {
			return "", errors.New("the path contains a control character")
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", errors.New("the path cannot contain ..")
		}
	}
	return path.Clean(p), nil
}

// validateBrowse checks what a listing or a download needs on top of the
// destination: a snapshot, one volume, a path inside it.
func validateBrowse(req backupRequest, download bool) (string, error) {
	if err := validateRequest(req, false); err != nil {
		return "", err
	}
	if !snapshotIDRe.MatchString(req.Snapshot) {
		return "", errors.New("invalid snapshot id")
	}
	if !safeNameRe.MatchString(req.Volume) {
		return "", errors.New("invalid volume name")
	}
	p, err := cleanBrowsePath(req.Path)
	if err != nil {
		return "", err
	}
	if req.Archive != "" && req.Archive != "tar" && req.Archive != "zip" {
		return "", errors.New("the archive format must be tar or zip")
	}
	if download && !safeNameRe.MatchString(req.DownloadID) {
		return "", errors.New("invalid download id")
	}
	return p, nil
}

// snapshotInVolume opens a snapshot at the folder of one volume.
func snapshotInVolume(req backupRequest) string {
	return req.Snapshot + ":/volumes/" + req.Volume
}

// ---- reading restic's output as it comes

// lsCollector reads `restic ls --json` line by line. The first line is the
// snapshot itself, the others are nodes; the folder that was asked for is among
// them (as itself) and is not an entry of its own listing.
type lsCollector struct {
	want    string
	max     int
	pending []byte
	list    browseListing
}

func (c *lsCollector) Write(p []byte) (int, error) {
	c.pending = append(c.pending, p...)
	for {
		i := bytes.IndexByte(c.pending, '\n')
		if i < 0 {
			break
		}
		c.line(c.pending[:i])
		c.pending = c.pending[i+1:]
	}
	if len(c.pending) > 1<<20 { // a line this long is not restic's
		c.pending = nil
	}
	return len(p), nil
}

func (c *lsCollector) line(b []byte) {
	var n struct {
		StructType  string `json:"struct_type"`
		Name        string `json:"name"`
		Type        string `json:"type"`
		Path        string `json:"path"`
		Size        int64  `json:"size"`
		MTime       string `json:"mtime"`
		Permissions string `json:"permissions"`
	}
	if json.Unmarshal(b, &n) != nil || n.StructType != "node" || n.Path == c.want {
		return
	}
	c.list.Total++
	if len(c.list.Entries) >= c.max {
		c.list.Truncated = true
		return
	}
	kind := n.Type
	switch kind {
	case "dir", "file", "symlink":
	default:
		kind = "other"
	}
	c.list.Entries = append(c.list.Entries, browseEntry{Name: n.Name, Type: kind, Size: n.Size, Time: n.MTime, Mode: n.Permissions})
}

// resticStream runs one restic command and sends its standard output to w as it
// is produced, instead of keeping it: a file of any size can pass through.
func (s *backupSession) resticStream(ctx context.Context, w io.Writer, resticArgs ...string) resticOut {
	s.mu.Lock()
	s.seq++
	name := fmt.Sprintf("%s-%d", s.prefix, s.seq)
	s.mu.Unlock()

	cmd := exec.CommandContext(ctx, "docker", s.dockerRunArgs(name, nil, resticArgs)...)
	cmd.Env = resticEnv(s.req.Dest)
	stderr := &capBuffer{max: 256 << 10}
	cmd.Stdout, cmd.Stderr = w, stderr
	cmd.Cancel = func() error {
		_ = exec.Command("docker", "stop", "-t", "20", name).Run()
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = 40 * time.Second

	err := cmd.Run()
	exit := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exit = ee.ExitCode()
		} else {
			exit = 125
			stderr.Write([]byte(err.Error()))
		}
	}
	return resticOut{Exit: exit, Stderr: scrub(stderr.String(), s.req.Dest.secrets()...)}
}

// ---- listing a folder

func backupList(ctx context.Context, req backupRequest, id string) ([]byte, error) {
	want, err := validateBrowse(req, false)
	if err != nil {
		return nil, err
	}
	return runQuick(ctx, req, id, func(s *backupSession) (any, error) {
		col := &lsCollector{want: want, max: maxBrowseEntries, list: browseListing{Path: want, Entries: []browseEntry{}}}
		o := s.resticStream(ctx, col, "ls", "--json", "--long", snapshotInVolume(req), want)
		if o.Exit != 0 {
			_, msg := classify(o)
			return nil, errors.New(msg)
		}
		return col.list, nil
	})
}

// ---- sending a file or a folder to the controller

// startBackupDownload checks the request, starts the transfer in the background
// and answers at once: the controller is waiting for the stream, not for this reply.
func startBackupDownload(msg tunnelMessage) ([]byte, error) {
	req := msg.Backup
	if req == nil {
		return nil, errors.New("no backup request")
	}
	if _, err := validateBrowse(*req, true); err != nil {
		return nil, err
	}
	select {
	case downloadGate <- struct{}{}:
	default:
		return nil, errors.New("this host is already sending two downloads: try again when one has finished")
	}
	go func() {
		defer func() { <-downloadGate }()
		runDownload(*req)
	}()
	return []byte(`{"accepted":true}`), nil
}

func runDownload(req backupRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), downloadTimeout)
	defer cancel()

	fail := func(msg string) {
		msg = scrub(msg, req.Dest.secrets()...)
		// not ctx: it may have been cancelled to stop restic, and the person is waiting for this
		tell, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if err := postDownload(tell, req.DownloadID, nil, msg); err != nil {
			log.Println("backup: download", req.DownloadID, "could not be reported:", err)
		}
	}
	p, _ := cleanBrowsePath(req.Path) // validated when the request arrived
	s, err := newBackupSession(ctx, req, "dl-"+req.DownloadID)
	if err != nil {
		fail(err.Error())
		return
	}
	defer s.Close()

	args := []string{"dump"}
	if req.Archive != "" {
		args = append(args, "--archive", req.Archive)
	}
	args = append(args, snapshotInVolume(req), p)

	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		o := s.resticStream(ctx, pw, args...)
		if o.Exit != 0 {
			_, msg := classify(o)
			pw.CloseWithError(errors.New(msg))
			return
		}
		pw.Close()
	}()

	// restic that fails before it has written a byte (a path that is not in the
	// snapshot, a lock, a wrong key) is told to the controller as a message, which
	// the person sees; a failure after the first byte can only cut the stream.
	body := bufio.NewReaderSize(pr, 64<<10)
	if _, err := body.Peek(1); err != nil && !errors.Is(err, io.EOF) {
		cancel()
		<-done
		fail(err.Error())
		return
	}
	err = postDownload(ctx, req.DownloadID, body, "")
	if err != nil {
		log.Println("backup: download", req.DownloadID, "stopped:", err)
	}
	// Whatever happened, nobody reads any more: a restic still writing into the
	// pipe would wait for hours (and keep its container) for a reader that left.
	pr.CloseWithError(io.ErrClosedPipe)
	cancel()
	<-done
}

// postDownload gives the controller the stream (or, with message set, the reason
// there is none). The reporting client has a short timeout for small requests,
// so a transfer uses its transport without one.
func postDownload(ctx context.Context, id string, body io.Reader, message string) error {
	backupReporter.mu.Lock()
	client, base := backupReporter.client, backupReporter.base
	backupReporter.mu.Unlock()
	if client == nil || base == "" {
		return errors.New("no controller to send it to")
	}
	if body == nil {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/agent/backup-downloads/"+id, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if message != "" {
		req.Header.Set("X-Wharf-Error", url.QueryEscape(clipText(message, maxErrorHeader)))
	}
	resp, err := (&http.Client{Transport: client.Transport}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the controller answered %s", resp.Status)
	}
	return nil
}

func clipText(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
