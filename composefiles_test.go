package main

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestComposeFilesPrefersTheListAndFallsBackToThePath(t *testing.T) {
	cases := []struct {
		cmd  commandResponse
		want []string
	}{
		{commandResponse{ComposePath: "compose.yaml"}, []string{"compose.yaml"}},
		{commandResponse{ComposePath: "a.yaml", ComposePaths: []string{"a.yaml", "b.yaml"}}, []string{"a.yaml", "b.yaml"}},
		{commandResponse{}, nil},
	}
	for _, c := range cases {
		if got := composeFiles(c.cmd); !reflect.DeepEqual(got, c.want) {
			t.Errorf("composeFiles(%+v) = %v, want %v", c.cmd, got, c.want)
		}
	}
}

func TestComposeFileArgs(t *testing.T) {
	got := composeFileArgs([]string{"a.yaml", "deploy/b.yaml"})
	want := []string{"-f", "a.yaml", "-f", "deploy/b.yaml"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestMergeOneFileIsReturnedUntouched(t *testing.T) {
	src := "services:\n  web:\n    image: nginx:${TAG}   # keep me\n"
	got, err := mergeComposeFiles([]string{src})
	if err != nil || got != src {
		t.Fatalf("got %q, err %v", got, err)
	}
}

func parse(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := yaml.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("merged document is not YAML: %v\n%s", err, s)
	}
	return m
}

func TestMergeLaterFilesCompleteAndReplace(t *testing.T) {
	base := `
services:
  web:
    image: nginx:1
    labels:
      wharf.update.policy: propose
      keep: me
    ports: ["80:80"]
  db:
    image: postgres:16
secrets:
  token:
    file: ./secrets/TOKEN
`
	prod := `
services:
  web:
    image: nginx:2
    labels:
      - wharf.update.policy=auto
      - wharf.update.window=02:00-05:00
    ports: ["8080:80"]
  cache:
    image: redis:7
secrets:
  cert:
    file: ./secrets/CERT
`
	merged, err := mergeComposeFiles([]string{base, prod})
	if err != nil {
		t.Fatal(err)
	}
	doc := parse(t, merged)
	services := doc["services"].(map[string]any)
	web := services["web"].(map[string]any)
	if web["image"] != "nginx:2" {
		t.Errorf("image = %v, want the later file's", web["image"])
	}
	labels := web["labels"].(map[string]any)
	if labels["wharf.update.policy"] != "auto" || labels["wharf.update.window"] != "02:00-05:00" || labels["keep"] != "me" {
		t.Errorf("labels = %v: later list-form labels must override and the others be kept", labels)
	}
	if services["db"].(map[string]any)["image"] != "postgres:16" || services["cache"].(map[string]any)["image"] != "redis:7" {
		t.Errorf("a service from only one file went missing: %v", services)
	}
	keys := fileSecretKeys(merged)
	if !keys["TOKEN"] || !keys["CERT"] || len(keys) != 2 {
		t.Errorf("secret files = %v, want TOKEN and CERT from both files", keys)
	}
}

func TestMergeKeepsVariableReferencesAsText(t *testing.T) {
	a := "services:\n  web:\n    image: nginx\n    environment:\n      A: ${ALPHA}\n"
	b := "services:\n  web:\n    environment:\n      B: ${BETA:-x}\n"
	merged, err := mergeComposeFiles([]string{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(merged, "${ALPHA}") || !strings.Contains(merged, "${BETA:-x}") {
		t.Fatalf("a reference was lost or interpolated:\n%s", merged)
	}
}

func TestMergeDoesNotLetALaterFileEditAnEarlierOne(t *testing.T) {
	a := "services:\n  web:\n    labels:\n      x: \"1\"\n"
	b := "services:\n  web:\n    labels:\n      y: \"2\"\n"
	c := "services:\n  web:\n    labels:\n      z: \"3\"\n"
	one, _ := mergeComposeFiles([]string{a, b})
	two, _ := mergeComposeFiles([]string{a, c})
	if strings.Contains(two, "y:") || strings.Contains(one, "z:") {
		t.Fatalf("merges leaked into each other:\n%s\n%s", one, two)
	}
}

func TestMergeNamesTheFileThatIsNotYAML(t *testing.T) {
	_, err := mergeComposeFiles([]string{"services: {}\n", "services: [unclosed"})
	if err == nil || !strings.Contains(err.Error(), "compose file 2") {
		t.Fatalf("err = %v, want it to name the second file", err)
	}
}
