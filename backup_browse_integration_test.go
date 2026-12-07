//go:build integration

// Browsing a snapshot and downloading from it, against a real restic repository
// on a real S3 gateway (versitygw) and a real Docker daemon. The test starts its
// own gateway, like the S3 one:
//
//	go test -tags integration -run IntegrationBrowse -v .
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"
)

// sink stands in for the controller: it keeps what each download POSTs.
type sinkResult struct {
	body []byte
	msg  string
}

func newDownloadSink(t *testing.T, readOnly int) (chan sinkResult, func()) {
	t.Helper()
	results := make(chan sinkResult, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		msg, _ := url.QueryUnescape(r.Header.Get("X-Wharf-Error"))
		var b []byte
		if readOnly > 0 { // a controller whose browser went away after a little
			b = make([]byte, readOnly)
			n, _ := io.ReadFull(r.Body, b)
			b = b[:n]
		} else {
			b, _ = io.ReadAll(r.Body)
		}
		results <- sinkResult{body: b, msg: msg}
		w.WriteHeader(http.StatusNoContent)
	}))
	setBackupReporter(srv.Client(), srv.URL)
	return results, func() { setBackupReporter(nil, ""); srv.Close() }
}

func listNames(t *testing.T, ctx context.Context, req backupRequest, id string) (map[string]browseEntry, browseListing) {
	t.Helper()
	out, err := backupList(ctx, req, id)
	if err != nil {
		t.Fatalf("list %q: %v", req.Path, err)
	}
	var l browseListing
	if err := json.Unmarshal(out, &l); err != nil {
		t.Fatal(err)
	}
	m := map[string]browseEntry{}
	for _, e := range l.Entries {
		m[e.Name] = e
	}
	return m, l
}

func TestIntegrationBrowseAndDownloadFromAnS3Repository(t *testing.T) {
	endpoint, _ := startGateway(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	dest := s3Dest(endpoint)

	src := "wharf-it-browse-src"
	cleanup := func() { exec.Command("docker", "volume", "rm", "-f", src).Run() }
	cleanup()
	defer cleanup()
	sh(t, "volume", "create", src)
	sh(t, "run", "--rm", "-v", src+":/d", "alpine", "sh", "-c",
		`mkdir -p /d/sub /d/empty && echo alpha > /d/a.txt && head -c 3000000 /dev/urandom > /d/sub/big.bin && echo beta > "/d/sub/with space.txt" && ln -s a.txt /d/link`)
	bigSum := strings.Fields(sh(t, "run", "--rm", "-v", src+":/d:ro", "alpine", "sha256sum", "/d/sub/big.bin"))[0]

	base := backupRequest{Dest: dest, HostTag: "wharf-host1", Volumes: []string{src}}
	if _, err := backupInit(ctx, base, "it-br-init"); err != nil {
		t.Fatalf("init: %v", err)
	}
	if r := executeRun(ctx, func() backupRequest { r := base; r.RunID, r.Mode = "it-br-run", "live"; return r }(), false); r.Status != "success" {
		t.Fatalf("backup: %+v", r)
	}
	qreq := base
	qreq.Volume = src
	out, err := backupSnapshots(ctx, qreq, "it-br-snaps")
	if err != nil {
		t.Fatal(err)
	}
	var snaps struct{ Snapshots []resticSnapshot }
	json.Unmarshal(out, &snaps)
	if len(snaps.Snapshots) != 1 {
		t.Fatalf("snapshots: %s", out)
	}
	snap := snaps.Snapshots[0].ID

	at := func(p string) backupRequest {
		r := base
		r.Snapshot, r.Volume, r.Path = snap, src, p
		return r
	}

	// 1. the volume's root, then a folder: only direct children, the folder itself is not one of them
	root, rl := listNames(t, ctx, at("/"), "it-br-ls1")
	for _, want := range []string{"a.txt", "sub", "empty", "link"} {
		if _, ok := root[want]; !ok {
			t.Errorf("the root lacks %q: %+v", want, rl.Entries)
		}
	}
	if root["sub"].Type != "dir" || root["a.txt"].Type != "file" || root["a.txt"].Size != 6 || root["link"].Type != "symlink" {
		t.Errorf("root entries: %+v", root)
	}
	if _, deep := root["big.bin"]; deep || rl.Total != 4 {
		t.Errorf("a listing is one level deep: %+v", rl)
	}
	sub, _ := listNames(t, ctx, at("/sub"), "it-br-ls2")
	if len(sub) != 2 || sub["big.bin"].Size != 3000000 || sub["with space.txt"].Type != "file" {
		t.Errorf("/sub: %+v", sub)
	}
	if _, self := sub["sub"]; self {
		t.Error("the folder is not its own entry")
	}

	// 2. a path that is not in the snapshot lists nothing; one that leaves the volume is refused before restic
	if gone, _ := listNames(t, ctx, at("/nope"), "it-br-ls3"); len(gone) != 0 {
		t.Errorf("a path that is not there: %+v", gone)
	}
	if _, err := backupList(ctx, at("/../../etc"), "it-br-ls4"); err == nil {
		t.Error("a path going up must be refused")
	}

	// 3. downloads: a small file, a big one byte for byte, folders as zip and tar, the whole volume
	results, stop := newDownloadSink(t, 0)
	defer stop()
	download := func(id, p, archive string) sinkResult {
		t.Helper()
		r := at(p)
		r.Archive, r.DownloadID = archive, id
		runDownload(r)
		select {
		case res := <-results:
			return res
		case <-time.After(5 * time.Second):
			t.Fatalf("download %s: the controller received nothing", id)
		}
		return sinkResult{}
	}

	if r := download("dlit1", "/a.txt", ""); r.msg != "" || string(r.body) != "alpha\n" {
		t.Errorf("a small file: %+v", r)
	}
	r := download("dlit2", "/sub/big.bin", "")
	if sum := sha256.Sum256(r.body); r.msg != "" || hex.EncodeToString(sum[:]) != bigSum || len(r.body) != 3000000 {
		t.Errorf("a big file must arrive byte for byte: msg=%q len=%d", r.msg, len(r.body))
	}
	r = download("dlit3", "/sub", "zip")
	zr, err := zip.NewReader(bytes.NewReader(r.body), int64(len(r.body)))
	if err != nil {
		t.Fatalf("the folder as a zip: %v (msg=%q)", err, r.msg)
	}
	var zipped []string
	for _, f := range zr.File {
		zipped = append(zipped, f.Name)
	}
	sort.Strings(zipped)
	if got := strings.Join(zipped, ","); got != "sub/big.bin,sub/with space.txt" {
		t.Errorf("the zip of /sub holds %s", got)
	}
	r = download("dlit4", "/", "tar")
	tr := tar.NewReader(bytes.NewReader(r.body))
	var tarred []string
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		tarred = append(tarred, h.Name)
	}
	sort.Strings(tarred)
	if got := strings.Join(tarred, ","); !strings.Contains(got, "a.txt") || !strings.Contains(got, "sub/big.bin") || !strings.Contains(got, "empty/") {
		t.Errorf("the whole volume as a tar holds %s", got)
	}

	// 4. what restic cannot do before the first byte is told as a message, not sent as an empty file
	r = download("dlit5", "/nope", "")
	if r.msg == "" || len(r.body) != 0 || !strings.Contains(r.msg, "not in this snapshot") {
		t.Errorf("a path that is not there: %+v", r)
	}
	bad := at("/a.txt")
	bad.Dest.RepoPassword = "not-the-repo-password"
	bad.DownloadID = "dlit6"
	runDownload(bad)
	if r := <-results; !strings.Contains(r.msg, "repository password is wrong") || strings.Contains(r.msg, bad.Dest.RepoPassword) {
		t.Errorf("a wrong repository password: %+v", r)
	}

	// 5. a controller that stops reading releases the agent: restic is stopped, nothing is left behind
	stop()
	early, stop2 := newDownloadSink(t, 1000)
	defer stop2()
	began := time.Now()
	big := at("/sub/big.bin")
	big.DownloadID = "dlit7"
	runDownload(big)
	if took := time.Since(began); took > 90*time.Second {
		t.Errorf("a download nobody reads took %s to give up", took)
	}
	select {
	case r := <-early:
		if len(r.body) == 0 || len(r.body) > 1000 {
			t.Errorf("it read %d bytes", len(r.body))
		}
	default:
		t.Error("the stand-in controller saw nothing")
	}

	if left := sh(t, "ps", "-aq", "--filter", "label="+backupLabel); left != "" {
		t.Errorf("helper containers left behind: %s", left)
	}
	if left := sh(t, "volume", "ls", "-q", "--filter", "label="+backupLabel); left != "" {
		t.Errorf("volumes left behind: %s", left)
	}
}
