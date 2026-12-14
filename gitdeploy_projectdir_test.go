package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Compose's project directory is the folder of the first -f file, and that is
// where it reads .env and resolves ./secrets/KEY from. A stack whose first
// compose file is in a sub-folder (node1/node.yaml,compose.yaml) used to get
// both at the root of the clone, where Compose never looked: an
// environment:-sourced secret was "not set" at start.
func TestGitDeployWritesSecretsNextToTheFirstComposeFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as a fake docker")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	// A repository with the compose file in a sub-folder, an override at the root.
	repo := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("node1/node.yaml", "services:\n  app:\n    environment:\n      NODE: one\n")
	write("node1/secrets.refs.yaml", "FROM_ENV: ref+infisical://p/prod/x#/a\nFROM_FILE: ref+infisical://p/prod/x#/b\n")
	write("compose.yaml", "services:\n  app:\n    image: busybox\n    secrets: [from_env, from_file]\n"+
		"secrets:\n  from_env:\n    environment: FROM_ENV\n  from_file:\n    file: ./secrets/FROM_FILE\n")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "x"},
	} {
		c := exec.Command("git", args...)
		c.Dir = repo
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	// A fake docker that notes, when it is asked to "up", where .env and the
	// secret file are, and does nothing else.
	bin := t.TempDir()
	record := filepath.Join(t.TempDir(), "record")
	script := "#!/bin/sh\n" +
		"case \" $* \" in *\" up \"*)\n" +
		"  [ -f \"$PWD/node1/.env\" ] && echo env-in-project-folder >> \"$RECORD\"\n" +
		"  [ -f \"$PWD/.env\" ] && echo env-at-root >> \"$RECORD\"\n" +
		"  [ -f \"$PWD/node1/secrets/FROM_FILE\" ] && echo secret-file-in-project-folder >> \"$RECORD\"\n" +
		"  [ -f \"$PWD/secrets/FROM_FILE\" ] && echo secret-file-at-root >> \"$RECORD\"\n" +
		";; esac\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("RECORD", record)

	// A controller that resolves the references.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"env":{"FROM_ENV":"value-one","FROM_FILE":"value-two"}}`))
	}))
	defer srv.Close()

	old := stacksDir
	stacksDir = t.TempDir()
	t.Cleanup(func() { stacksDir = old })

	status, output, _ := runGitDeploy(srv.Client(), srv.URL, commandResponse{
		DeploymentID: "d1",
		StackID:      "node1",
		SourceType:   "git",
		Action:       "up",
		RepoURL:      repo,
		Branch:       "main",
		ComposePaths: []string{"node1/node.yaml", "compose.yaml"},
	})
	if status != "succeeded" {
		t.Fatalf("deploy %s: %s", status, output)
	}

	got, _ := os.ReadFile(record)
	seen := string(got)
	for _, want := range []string{"env-in-project-folder", "secret-file-in-project-folder"} {
		if !strings.Contains(seen, want) {
			t.Errorf("at `up`, expected %s; the fake docker saw:\n%s", want, seen)
		}
	}
	for _, unwanted := range []string{"env-at-root", "secret-file-at-root"} {
		if strings.Contains(seen, unwanted) {
			t.Errorf("%s: Compose would not read it from there", unwanted)
		}
	}

	clone := filepath.Join(stacksDir, "node1")
	if _, err := os.Stat(filepath.Join(clone, "node1", ".env")); !os.IsNotExist(err) {
		t.Errorf(".env must be removed after the deploy: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(clone, "node1", "secrets", "FROM_FILE")); err != nil || string(b) != "value-two" {
		t.Errorf("the file secret must stay for the bind mount: %q, %v", b, err)
	}
}
