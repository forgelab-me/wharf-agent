package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestBrowsePathsStayInsideTheVolume(t *testing.T) {
	for in, want := range map[string]string{
		"":              "/",
		"/":             "/",
		"/app":          "/app",
		"/app/":         "/app",
		"/app//conf/./": "/app/conf",
		"/with space/é": "/with space/é",
	} {
		got, err := cleanBrowsePath(in)
		if err != nil || got != want {
			t.Errorf("%q → %q %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"app", "../etc", "/../etc", "/a/../../etc", "/a/..", "/a\x00b", "/a\nb", "/" + strings.Repeat("x", 1100), "-r"} {
		if _, err := cleanBrowsePath(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func browseReq() backupRequest {
	return backupRequest{Dest: goodS3Dest(), HostTag: "wharf-h1", Snapshot: "93351c4d", Volume: "blog_data", Path: "/app", DownloadID: "dl0123abcd"}
}

func TestBrowseRequestsAreValidated(t *testing.T) {
	if _, err := validateBrowse(browseReq(), true); err != nil {
		t.Fatalf("a sound request: %v", err)
	}
	for name, mutate := range map[string]func(*backupRequest){
		"a snapshot that is a flag":  func(r *backupRequest) { r.Snapshot = "--help" },
		"latest":                     func(r *backupRequest) { r.Snapshot = "latest" },
		"a short snapshot id":        func(r *backupRequest) { r.Snapshot = "abc" },
		"a snapshot with a path":     func(r *backupRequest) { r.Snapshot = "93351c4d:/etc" },
		"a volume that is a path":    func(r *backupRequest) { r.Volume = "../x" },
		"no volume":                  func(r *backupRequest) { r.Volume = "" },
		"a path going up":            func(r *backupRequest) { r.Path = "/../x" },
		"an unknown archive":         func(r *backupRequest) { r.Archive = "rar" },
		"a download id with a slash": func(r *backupRequest) { r.DownloadID = "../x" },
		"no download id":             func(r *backupRequest) { r.DownloadID = "" },
		"a bad destination":          func(r *backupRequest) { r.Dest.Endpoint = "ftp://x" },
	} {
		r := browseReq()
		mutate(&r)
		if _, err := validateBrowse(r, true); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
	// a listing needs no download id
	r := browseReq()
	r.DownloadID = ""
	if _, err := validateBrowse(r, false); err != nil {
		t.Errorf("a listing: %v", err)
	}
}

func TestTheSnapshotIsOpenedAtTheVolumeSoNothingElseCanBeNamed(t *testing.T) {
	if got := snapshotInVolume(browseReq()); got != "93351c4d:/volumes/blog_data" {
		t.Errorf("got %q", got)
	}
	// the arguments of the helper hold no secret
	s := &backupSession{req: browseReq(), prefix: "wharf-bk-x"}
	args := strings.Join(s.dockerRunArgs("n", nil, []string{"dump", "--archive", "zip", snapshotInVolume(browseReq()), "/app"}), " ")
	for _, secret := range s.req.Dest.secrets() {
		if secret != "" && strings.Contains(args, secret) {
			t.Errorf("a secret is on the command line: %s", args)
		}
	}
	if !strings.Contains(args, "dump --archive zip 93351c4d:/volumes/blog_data /app") {
		t.Errorf("the dump command: %s", args)
	}
}

const resticLsRoot = `{"time":"2026-12-07T15:21:00Z","hostname":"wharf-h1","id":"93351c4d","message_type":"snapshot","struct_type":"snapshot"}
{"name":"app","type":"dir","path":"/app","permissions":"drwxr-xr-x","mtime":"2026-12-07T15:20:55Z","message_type":"node","struct_type":"node"}
{"name":"emptydir","type":"dir","path":"/emptydir","permissions":"drwxr-xr-x","mtime":"2026-12-07T15:20:55Z","message_type":"node","struct_type":"node"}
{"name":"top.txt","type":"file","path":"/top.txt","size":4,"permissions":"-rw-r--r--","mtime":"2026-12-07T15:20:55Z","message_type":"node","struct_type":"node"}
{"name":"link","type":"symlink","path":"/link","permissions":"Lrwxrwxrwx","message_type":"node","struct_type":"node"}
{"name":"sock","type":"socket","path":"/sock","message_type":"node","struct_type":"node"}
`

func TestAFolderListingIsReadFromResticsJSON(t *testing.T) {
	c := &lsCollector{want: "/", max: 100, list: browseListing{Path: "/", Entries: []browseEntry{}}}
	// restic writes in arbitrary pieces
	for _, piece := range chunks(resticLsRoot, 37) {
		c.Write([]byte(piece))
	}
	l := c.list
	if l.Total != 5 || l.Truncated || len(l.Entries) != 5 {
		t.Fatalf("%+v", l)
	}
	byName := map[string]browseEntry{}
	for _, e := range l.Entries {
		byName[e.Name] = e
	}
	if e := byName["top.txt"]; e.Type != "file" || e.Size != 4 || e.Mode != "-rw-r--r--" || e.Time == "" {
		t.Errorf("a file: %+v", e)
	}
	if byName["app"].Type != "dir" || byName["link"].Type != "symlink" || byName["sock"].Type != "other" {
		t.Errorf("types: %+v", byName)
	}
}

func TestTheFolderItselfIsNotOneOfItsEntriesAndAHugeFolderIsCut(t *testing.T) {
	// listing /app: restic first prints the folder's own node
	self := `{"name":"app","type":"dir","path":"/app","message_type":"node","struct_type":"node"}` + "\n"
	c := &lsCollector{want: "/app", max: 3}
	c.Write([]byte(self))
	for i := 0; i < 10; i++ {
		c.Write([]byte(`{"name":"f` + string(rune('0'+i)) + `","type":"file","path":"/app/f` + string(rune('0'+i)) + `","size":1,"struct_type":"node"}` + "\n"))
	}
	if c.list.Total != 10 || len(c.list.Entries) != 3 || !c.list.Truncated {
		t.Errorf("%+v", c.list)
	}
	// noise is ignored, and a line with no end does not grow without limit
	c = &lsCollector{want: "/", max: 3}
	c.Write([]byte("not json\n{\"struct_type\":\"snapshot\"}\n"))
	c.Write([]byte(strings.Repeat("x", 2<<20)))
	if c.list.Total != 0 || len(c.pending) > 1<<20 {
		t.Errorf("%+v pending=%d", c.list, len(c.pending))
	}
}

func chunks(s string, n int) []string {
	var out []string
	for len(s) > n {
		out, s = append(out, s[:n]), s[n:]
	}
	return append(out, s)
}

func TestAPathThatIsNotInTheSnapshotIsSaidSo(t *testing.T) {
	o := resticOut{Exit: 1, Stderr: "Fatal: cannot dump file: path \"/nope\" not found in snapshot\n"}
	if _, msg := classify(o); msg != "that file or folder is not in this snapshot" {
		t.Errorf("got %q", msg)
	}
}

func TestACertificateFailureIsTolerableToReadInAHeader(t *testing.T) {
	got := clipText("line one\nline two\x00 "+strings.Repeat("é", 600), 100)
	if strings.ContainsAny(got, "\n\x00") || len(got) > 110 {
		t.Errorf("%q", got)
	}
}

// postDownload against a stand-in for the controller.
func TestTheDownloadIsPostedAsAStreamOrAsAMessage(t *testing.T) {
	type seen struct {
		path, msg, body, ctype string
	}
	got := make(chan seen, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		msg, _ := url.QueryUnescape(r.Header.Get("X-Wharf-Error"))
		got <- seen{r.URL.Path, msg, string(b), r.Header.Get("Content-Type")}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	setBackupReporter(srv.Client(), srv.URL)
	defer setBackupReporter(nil, "")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := postDownload(ctx, "dl1", strings.NewReader("file content"), ""); err != nil {
		t.Fatal(err)
	}
	if s := <-got; s.path != "/agent/backup-downloads/dl1" || s.body != "file content" || s.msg != "" || s.ctype != "application/octet-stream" {
		t.Errorf("a stream: %+v", s)
	}
	if err := postDownload(ctx, "dl2", nil, "path \"/x\" not found in snapshot"); err != nil {
		t.Fatal(err)
	}
	if s := <-got; s.body != "" || s.msg != `path "/x" not found in snapshot` {
		t.Errorf("a message: %+v", s)
	}

	// the controller refusing (an identifier it does not know) is an error, not a silent success
	refuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "unknown download", 404) }))
	defer refuse.Close()
	setBackupReporter(refuse.Client(), refuse.URL)
	if err := postDownload(ctx, "dl3", strings.NewReader("x"), ""); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("a refusal: %v", err)
	}
}

func TestOnlyTwoDownloadsRunAtOnceOnAHost(t *testing.T) {
	downloadGate <- struct{}{}
	downloadGate <- struct{}{}
	defer func() { <-downloadGate; <-downloadGate }()
	r := browseReq()
	_, err := startBackupDownload(tunnelMessage{Action: "backup_dump", Backup: &r})
	if err == nil || !strings.Contains(err.Error(), "already sending two downloads") {
		t.Errorf("a third download must wait: %v", err)
	}
	bad := browseReq()
	bad.Path = "/../x"
	if _, err := startBackupDownload(tunnelMessage{Action: "backup_dump", Backup: &bad}); err == nil || strings.Contains(err.Error(), "already") {
		t.Errorf("a request that is not sound is refused for what it is: %v", err)
	}
}
