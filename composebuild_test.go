package main

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestComposeBuildPlan(t *testing.T) {
	cases := []struct {
		name         string
		content      string
		wantBuild    bool
		wantPullable []string
	}{
		{"registry only", "services:\n  b:\n    image: busybox\n  a:\n    image: nginx\n", false, []string{"a", "b"}},
		{"build short form", "services:\n  app:\n    build: .\n  db:\n    image: postgres\n", true, []string{"db"}},
		{"build long form with image name", "services:\n  app:\n    image: me/app:dev\n    build:\n      context: ./app\n", true, nil},
		{"empty build is not a build", "services:\n  app:\n    image: nginx\n    build:\n", false, []string{"app"}},
		{"not a compose file", "::: not yaml", false, nil},
		{"empty", "", false, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			build, pullable := composeBuildPlan(c.content)
			if build != c.wantBuild || !reflect.DeepEqual(pullable, c.wantPullable) {
				t.Errorf("got (%v, %v), want (%v, %v)", build, pullable, c.wantBuild, c.wantPullable)
			}
		})
	}
}

// fakeComposeCLI puts a `docker` on PATH that appends its arguments to a file, one
// line per call, and fails any call whose arguments contain failOn.
func fakeComposeCLI(t *testing.T, failOn string) (record string) {
	t.Helper()
	bin := t.TempDir()
	record = filepath.Join(t.TempDir(), "record")
	name, script := "docker", "#!/bin/sh\necho \"$*\" >> \"$RECORD\"\n"
	if failOn != "" {
		script += "case \" $* \" in *\" " + failOn + " \"*) echo boom; exit 1;; esac\n"
	}
	script += "exit 0\n"
	if runtime.GOOS == "windows" {
		name = "docker.bat"
		script = "@echo off\r\necho %* >> \"%RECORD%\"\r\n"
		if failOn != "" {
			script += "echo %* | findstr /C:\" " + failOn + "\" >nul && (echo boom & exit /b 1)\r\n"
		}
		script += "exit /b 0\r\n"
	}
	if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("RECORD", record)
	return record
}

func recordedCalls(t *testing.T, record string) []string {
	t.Helper()
	b, _ := os.ReadFile(record)
	var calls []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			calls = append(calls, l)
		}
	}
	return calls
}

func TestRunComposeUpBuildsBeforeRecreating(t *testing.T) {
	record := fakeComposeCLI(t, "")
	content := "services:\n  app:\n    build: .\n  db:\n    image: postgres\n"

	status, output := runComposeUp(t.TempDir(), []string{"compose.yaml"}, "s", nil, content)
	if status != "succeeded" {
		t.Fatalf("status %s: %s", status, output)
	}
	calls := recordedCalls(t, record)
	want := []string{
		"compose -f compose.yaml -p s pull --ignore-pull-failures db",
		"compose -f compose.yaml -p s build --pull",
		"compose -f compose.yaml -p s up -d --remove-orphans --force-recreate",
	}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
}

func TestRunComposeUpWithoutBuildIsUnchanged(t *testing.T) {
	record := fakeComposeCLI(t, "")
	content := "services:\n  db:\n    image: postgres\n"

	if status, output := runComposeUp(t.TempDir(), []string{"compose.yaml"}, "s", nil, content); status != "succeeded" {
		t.Fatalf("status %s: %s", status, output)
	}
	want := []string{
		"compose -f compose.yaml -p s pull --ignore-pull-failures",
		"compose -f compose.yaml -p s up -d --remove-orphans --force-recreate",
	}
	if calls := recordedCalls(t, record); !reflect.DeepEqual(calls, want) {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
}

func TestRunComposeUpOnlyBuiltServicesSkipsThePull(t *testing.T) {
	record := fakeComposeCLI(t, "")
	content := "services:\n  app:\n    image: me/app\n    build: .\n"

	if status, output := runComposeUp(t.TempDir(), []string{"compose.yaml"}, "s", nil, content); status != "succeeded" {
		t.Fatalf("status %s: %s", status, output)
	}
	for _, c := range recordedCalls(t, record) {
		if strings.Contains(c, " pull") {
			t.Errorf("nothing comes from a registry, yet: %s", c)
		}
	}
}

func TestRunComposeUpFailedBuildLeavesContainersAlone(t *testing.T) {
	record := fakeComposeCLI(t, "build")
	content := "services:\n  app:\n    build: .\n"

	status, output := runComposeUp(t.TempDir(), []string{"compose.yaml"}, "s", nil, content)
	if status != "failed" {
		t.Fatalf("a failed build must fail the deploy, got %s", status)
	}
	if !strings.Contains(output, "boom") || !strings.Contains(output, "nothing was recreated") {
		t.Errorf("the build's own output and the consequence should be in the log:\n%s", output)
	}
	for _, c := range recordedCalls(t, record) {
		if strings.Contains(c, " up ") {
			t.Errorf("containers must not be recreated after a failed build: %s", c)
		}
	}
}
