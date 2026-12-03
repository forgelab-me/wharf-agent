package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A local stack's directory persists across deploys (unlike a Git stack's,
// which is wiped before every clone -- cf. runGitDeploy). writeEnvFile and
// writeSecretFiles must therefore reconcile dir/.env and dir/secrets/ to
// exactly the current deploy's state on every call, never leaving a
// previously-removed, renamed, or now-unused key's plaintext behind.

func composeFileSecret(key string) string {
	return "services:\n  app:\n    image: alpine\n    secrets:\n      - sec\nsecrets:\n  sec:\n    file: ./secrets/" + key + "\n"
}

const composeNoFileSecret = `services:
  app:
    image: alpine
    secrets:
      - sec
secrets:
  sec:
    environment: SOME_VAR
`

func TestWriteEnvFileRemovesStaleFileWhenEmptied(t *testing.T) {
	dir := t.TempDir()

	if err := writeEnvFile(dir, map[string]string{"DB_PASSWORD": "s3cret"}); err != nil {
		t.Fatalf("write: %v", err)
	}
	envPath := filepath.Join(dir, ".env")
	if _, err := os.Stat(envPath); err != nil {
		t.Fatalf(".env not written: %v", err)
	}

	if err := writeEnvFile(dir, map[string]string{}); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Fatalf("stale .env still present after secrets removed: err=%v", err)
	}
}

func TestWriteSecretFilesOnlyWritesKeysUsedViaFile(t *testing.T) {
	dir := t.TempDir()

	env := map[string]string{"DB_PASSWORD": "s3cret", "API_TOKEN": "sk-live"}
	// Only DB_PASSWORD is referenced by the compose file's "file:" source
	// -- API_TOKEN is one of the stack's configured secrets but isn't
	// consumed as a file by anything here, so it must get no file at all.
	if err := writeSecretFiles(dir, env, nil, composeFileSecret("DB_PASSWORD")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "secrets", "DB_PASSWORD")); err != nil {
		t.Fatalf("used secret file not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "secrets", "API_TOKEN")); !os.IsNotExist(err) {
		t.Fatalf("unused secret got a file written anyway: err=%v", err)
	}
}

func TestWriteSecretFilesWritesNothingWhenComposeNeverUsesFile(t *testing.T) {
	dir := t.TempDir()

	env := map[string]string{"SOME_VAR": "value"}
	if err := writeSecretFiles(dir, env, nil, composeNoFileSecret); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "secrets")); !os.IsNotExist(err) {
		t.Fatalf("secrets dir created even though no key is file-sourced: err=%v", err)
	}
}

func TestWriteSecretFilesRemovesRenamedKey(t *testing.T) {
	dir := t.TempDir()

	if err := writeSecretFiles(dir, map[string]string{"API_TOKEN": "sk-old"}, nil, composeFileSecret("API_TOKEN")); err != nil {
		t.Fatalf("write: %v", err)
	}
	oldPath := filepath.Join(dir, "secrets", "API_TOKEN")
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("secret file not written: %v", err)
	}

	if err := writeSecretFiles(dir, map[string]string{"NEW_API_TOKEN": "sk-new"}, nil, composeFileSecret("NEW_API_TOKEN")); err != nil {
		t.Fatalf("write renamed: %v", err)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("stale secret file for renamed key still present: err=%v", err)
	}
	newPath := filepath.Join(dir, "secrets", "NEW_API_TOKEN")
	if b, err := os.ReadFile(newPath); err != nil || string(b) != "sk-new" {
		t.Fatalf("new secret file wrong or missing: content=%q err=%v", b, err)
	}
}

func TestWriteSecretFilesRemovesFileWhenComposeStopsUsingIt(t *testing.T) {
	dir := t.TempDir()

	env := map[string]string{"API_TOKEN": "sk-old"}
	if err := writeSecretFiles(dir, env, nil, composeFileSecret("API_TOKEN")); err != nil {
		t.Fatalf("write: %v", err)
	}
	secretsDir := filepath.Join(dir, "secrets")
	if _, err := os.Stat(secretsDir); err != nil {
		t.Fatalf("secrets dir not created: %v", err)
	}

	// Same key, same value, but the compose file switched to environment:
	// sourcing -- the file must go away even though the secret itself
	// still exists.
	if err := writeSecretFiles(dir, env, nil, composeNoFileSecret); err != nil {
		t.Fatalf("write after switching source: %v", err)
	}
	if _, err := os.Stat(secretsDir); !os.IsNotExist(err) {
		t.Fatalf("stale secrets dir still present after compose stopped using file:: err=%v", err)
	}
}

func TestFileSecretKeysIgnoresEnvironmentSourced(t *testing.T) {
	compose := `services:
  app:
    image: alpine
secrets:
  a:
    file: ./secrets/FILE_KEY
  b:
    environment: ENV_KEY
`
	used := fileSecretKeys(compose)
	if !used["FILE_KEY"] {
		t.Fatalf("expected FILE_KEY to be considered used, got %v", used)
	}
	if used["ENV_KEY"] {
		t.Fatalf("environment:-sourced secret must not be treated as file-used, got %v", used)
	}
}

func TestEnvValueKeepsPlainValuesAndQuotesTheRest(t *testing.T) {
	for in, want := range map[string]string{
		"s3cret":                         "s3cret",
		"":                               "",
		"sk-live_1.2/x:y@z%+,=":          "sk-live_1.2/x:y@z%+,=",
		"username=Traefik\npassword=xxx": `"username=Traefik\npassword=xxx"`,
		"a #b":                           `"a #b"`,
		"pa$word":                        `"pa\$word"`,
		`it's "q" back\slash`:            `"it's \"q\" back\\slash"`,
		"crlf\r\n":                       `"crlf\r\n"`,
	} {
		if got := envValue(in); got != want {
			t.Errorf("envValue(%q) = %s, want %s", in, got, want)
		}
	}
}

// A value the controller marks as binary (a PKCS#12 certificate) is the
// base64 of a file: the secret file holds the file itself, byte for byte,
// while an ordinary secret next to it is written as it is.
func TestWriteSecretFilesDecodesBinaryKeys(t *testing.T) {
	dir := t.TempDir()
	pfx := []byte{0x30, 0x82, 0x01, 0x00, 0xff, 0x00, 0x7f, 0x80, 0xfe, '\n', '\r'}
	compose := "services:\n  app:\n    image: alpine\nsecrets:\n  pfx:\n    file: ./secrets/CERT_PFX\n  pw:\n    file: ./secrets/CERT_PASSWORD\n"
	env := map[string]string{"CERT_PFX": base64.StdEncoding.EncodeToString(pfx), "CERT_PASSWORD": "Abc1-def.ghi_jkl"}

	if err := writeSecretFiles(dir, env, map[string]bool{"CERT_PFX": true}, compose); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "secrets", "CERT_PFX")); err != nil || !bytes.Equal(got, pfx) {
		t.Fatalf("CERT_PFX = %x (%v), want the decoded file %x", got, err, pfx)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "secrets", "CERT_PASSWORD")); err != nil || string(got) != "Abc1-def.ghi_jkl" {
		t.Fatalf("CERT_PASSWORD = %q (%v), want it written as is", got, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "secrets", "CERT_PFX")); err == nil && runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("CERT_PFX mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestWriteSecretFilesRefusesBinaryKeyThatIsNotBase64(t *testing.T) {
	dir := t.TempDir()
	err := writeSecretFiles(dir, map[string]string{"CERT_PFX": "not base64 !!"}, map[string]bool{"CERT_PFX": true}, composeFileSecret("CERT_PFX"))
	if err == nil || strings.Contains(err.Error(), "!!") || !strings.Contains(err.Error(), "CERT_PFX") {
		t.Fatalf("err = %v, want a refusal that names the key without echoing the value", err)
	}
}

// Without the marker the value is written as text, which is what an agent
// that does not know about binary secrets does: the controller refuses to
// send it a binary one (cf. minAgentForBinarySecrets there).
func TestWriteSecretFilesWritesUnmarkedValuesAsText(t *testing.T) {
	dir := t.TempDir()
	value := base64.StdEncoding.EncodeToString([]byte{0x30, 0x82, 0xff})
	if err := writeSecretFiles(dir, map[string]string{"CERT_PFX": value}, nil, composeFileSecret("CERT_PFX")); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "secrets", "CERT_PFX")); string(got) != value {
		t.Fatalf("CERT_PFX = %q, want the text %q", got, value)
	}
}

// A compose file that reads ./secrets/X while the stack's variable is called
// something else makes Compose fail on a missing file, after it has already
// stopped the containers it recreates. The deploy output says so first.

const composeTwoFileSecrets = `services:
  app:
    image: alpine
secrets:
  api_manager_pfx:
    file: ./secrets/API_MANAGER_PFX
  api_pfx:
    file: ./secrets/API_PFX
  from_env:
    environment: SOME_VAR
`

func TestMissingFileSecretsNamesTheFilesNothingProvides(t *testing.T) {
	// the stack has the keys under another name: the exact mistake
	env := map[string]string{"SENTINET_API_MANAGER_PFX": "v1", "SENTINET_API_PFX": "v2"}
	got := missingFileSecrets(t.TempDir(), composeTwoFileSecrets, env)
	if want := "./secrets/API_MANAGER_PFX,./secrets/API_PFX"; strings.Join(got, ",") != want {
		t.Fatalf("missing = %v, want %s", got, want)
	}
}

func TestMissingFileSecretsIgnoresWhatIsProvided(t *testing.T) {
	env := map[string]string{"API_MANAGER_PFX": "v1", "API_PFX": "v2"}
	if got := missingFileSecrets(t.TempDir(), composeTwoFileSecrets, env); len(got) != 0 {
		t.Fatalf("missing = %v, want none when both keys are among the stack's variables", got)
	}
	// only one of the two is provided
	got := missingFileSecrets(t.TempDir(), composeTwoFileSecrets, map[string]string{"API_PFX": "v"})
	if len(got) != 1 || got[0] != "./secrets/API_MANAGER_PFX" {
		t.Fatalf("missing = %v, want only ./secrets/API_MANAGER_PFX", got)
	}
}

func TestMissingFileSecretsIgnoresAFileTheRepositoryShips(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "certs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "certs", "ca.pem"), []byte("public"), 0o644); err != nil {
		t.Fatal(err)
	}
	compose := "secrets:\n  ca:\n    file: ./certs/ca.pem\n  gone:\n    file: ./certs/gone.pem\n"
	got := missingFileSecrets(dir, compose, nil)
	if len(got) != 1 || got[0] != "./certs/gone.pem" {
		t.Fatalf("missing = %v, want only the file that is not there", got)
	}
}

func TestMissingFileSecretsLeavesWhatItCannotJudgeAlone(t *testing.T) {
	for name, compose := range map[string]string{
		"environment source":     "secrets:\n  s:\n    environment: SOME_VAR\n",
		"path with substitution": "secrets:\n  s:\n    file: ${SECRETS_DIR}/KEY\n",
		"no secrets":             "services:\n  app:\n    image: alpine\n",
		"malformed":              "secrets: [unclosed",
	} {
		if got := missingFileSecrets(t.TempDir(), compose, nil); len(got) != 0 {
			t.Errorf("%s: missing = %v, want none", name, got)
		}
	}
	// the same file declared by two secrets is reported once
	twice := "secrets:\n  a:\n    file: ./secrets/K\n  b:\n    file: ./secrets/K\n"
	if got := missingFileSecrets(t.TempDir(), twice, nil); len(got) != 1 {
		t.Errorf("missing = %v, want the file once", got)
	}
}

func TestMissingSecretsNoteListsNamesNeverValues(t *testing.T) {
	env := map[string]string{"SENTINET_API_PFX": "sk-live-do-not-print", "MSSQL_SA_PASSWORD": "hunter2"}
	note := missingSecretsNote([]string{"./secrets/API_PFX"}, env)

	for _, want := range []string{
		"warning: the compose file reads ./secrets/API_PFX, but the stack has no secret named API_PFX",
		"MSSQL_SA_PASSWORD, SENTINET_API_PFX", // sorted
	} {
		if !strings.Contains(note, want) {
			t.Errorf("note lacks %q:\n%s", want, note)
		}
	}
	for _, secret := range []string{"sk-live-do-not-print", "hunter2"} {
		if strings.Contains(note, secret) {
			t.Fatalf("the note leaks a value:\n%s", note)
		}
	}
}

func TestMissingSecretsNoteWithoutSecretsAndWithManyOfThem(t *testing.T) {
	if note := missingSecretsNote([]string{"./secrets/K"}, nil); !strings.Contains(note, "the stack has no secrets") {
		t.Errorf("note = %q, want it to say the stack has no secrets", note)
	}

	many := map[string]string{}
	for i := 0; i < maxListedSecrets+5; i++ {
		many[fmt.Sprintf("KEY_%02d", i)] = "v"
	}
	note := missingSecretsNote([]string{"./secrets/K"}, many)
	if !strings.Contains(note, "KEY_00") || strings.Contains(note, fmt.Sprintf("KEY_%02d", maxListedSecrets)) || !strings.Contains(note, ", and 5 more") {
		t.Errorf("a long list must be cut at %d names with the count left over:\n%s", maxListedSecrets, note)
	}
}
