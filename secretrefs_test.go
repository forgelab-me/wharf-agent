package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadRepoFile(t *testing.T) {
	dir := t.TempDir()

	if _, found, err := readRepoFile(filepath.Join(dir, "absent.yaml")); found || err != nil {
		t.Fatalf("absent file: found=%v err=%v, want neither", found, err)
	}

	regular := filepath.Join(dir, "secrets.refs.yaml")
	if err := os.WriteFile(regular, []byte("K: ref+sops://secrets.enc.yaml#/K\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	data, found, err := readRepoFile(regular)
	if !found || err != nil || !strings.HasPrefix(string(data), "K:") {
		t.Fatalf("regular file: data=%q found=%v err=%v", data, found, err)
	}

	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("top-secret-marker"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.yaml")
	if err := os.Symlink(outside, link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	data, found, err = readRepoFile(link)
	if found || err == nil || len(data) != 0 {
		t.Fatalf("symlink: data=%q found=%v err=%v, want a refusal", data, found, err)
	}

	big := filepath.Join(dir, "big.yaml")
	if err := os.WriteFile(big, make([]byte, maxSecretsFile+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, found, err := readRepoFile(big); found || err == nil {
		t.Fatalf("oversized file: found=%v err=%v, want a refusal", found, err)
	}
}

func TestResolveViaController(t *testing.T) {
	var got struct {
		DeploymentID, RefsBase64, EncBase64 string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/resolve" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			DeploymentID string `json:"deployment_id"`
			RefsBase64   string `json:"refs_base64"`
			EncBase64    string `json:"enc_base64"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		got.DeploymentID, got.RefsBase64, got.EncBase64 = req.DeploymentID, req.RefsBase64, req.EncBase64
		json.NewEncoder(w).Encode(map[string]any{
			"env":    map[string]string{"API_KEY": "k", "CERT_PFX": "MAABAg=="},
			"binary": []string{"CERT_PFX"},
			"notes":  []string{"secrets.enc.yaml keys not referenced (ignored): OTHER"},
		})
	}))
	defer srv.Close()

	env, binary, notes, err := resolveViaController(srv.Client(), srv.URL, "dep1", []byte("refs"), []byte("enc"))
	if err != nil {
		t.Fatal(err)
	}
	if env["API_KEY"] != "k" || len(notes) != 1 {
		t.Fatalf("env=%v notes=%v", env, notes)
	}
	if len(binary) != 1 || !binary["CERT_PFX"] {
		t.Fatalf("binary=%v, want only CERT_PFX", binary)
	}
	refs, _ := base64.StdEncoding.DecodeString(got.RefsBase64)
	enc, _ := base64.StdEncoding.DecodeString(got.EncBase64)
	if got.DeploymentID != "dep1" || string(refs) != "refs" || string(enc) != "enc" {
		t.Fatalf("request = %+v", got)
	}
}

func TestResolveViaControllerSurfacesRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "1 reference(s) could not be resolved:\n  K (vault://): no provider", http.StatusUnprocessableEntity)
	}))
	defer srv.Close()

	env, _, _, err := resolveViaController(srv.Client(), srv.URL, "dep1", []byte("refs"), nil)
	if err == nil || env != nil {
		t.Fatalf("env=%v err=%v, want a refusal", env, err)
	}
	if !strings.Contains(err.Error(), "422") || !strings.Contains(err.Error(), "K (vault://)") {
		t.Fatalf("err = %v", err)
	}
}

// pendingController answers 202 a number of times, then the environment.
func pendingController(t *testing.T, pendings int, calls *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		if *calls <= pendings {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]any{
				"pending":     []map[string]any{{"keys": []string{"TLS_CERT", "TLS_KEY"}, "message": "login.example.lan: being issued"}},
				"retry_after": 7,
				"give_up_at":  time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339),
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"env": map[string]string{"TLS_CERT": "PEM"}})
	}))
}

func recordSleeps(t *testing.T) *[]time.Duration {
	t.Helper()
	var slept []time.Duration
	old := certWaitSleep
	certWaitSleep = func(d time.Duration) { slept = append(slept, d) }
	t.Cleanup(func() { certWaitSleep = old })
	return &slept
}

func TestResolveWaitsWhileACertificateIsBeingIssued(t *testing.T) {
	slept := recordSleeps(t)
	var calls int
	srv := pendingController(t, 3, &calls)
	defer srv.Close()

	var progress []string
	env, _, _, err := resolveWaiting(srv.Client(), srv.URL, "dep1", []byte("refs"), nil, func(s string) { progress = append(progress, s) })
	if err != nil {
		t.Fatal(err)
	}
	if env["TLS_CERT"] != "PEM" || calls != 4 {
		t.Fatalf("env=%v calls=%d, want the environment after 3 waits", env, calls)
	}
	if len(*slept) != 3 || (*slept)[0] != 7*time.Second {
		t.Fatalf("slept %v, want 3 waits of the 7s the controller asked", *slept)
	}
	// said once while it waits, not at every attempt, then when it ends
	if len(progress) != 2 || !strings.Contains(progress[0], "login.example.lan: being issued") || !strings.Contains(progress[1], "ready after") {
		t.Fatalf("progress = %q", progress)
	}
}

func TestResolveViaControllerAlsoWaits(t *testing.T) {
	recordSleeps(t)
	var calls int
	srv := pendingController(t, 1, &calls)
	defer srv.Close()
	env, _, _, err := resolveViaController(srv.Client(), srv.URL, "dep1", []byte("refs"), nil)
	if err != nil || env["TLS_CERT"] != "PEM" {
		t.Fatalf("env=%v err=%v", env, err)
	}
}

func TestResolveWaitingSaysNothingWhenThereIsNothingToWaitFor(t *testing.T) {
	slept := recordSleeps(t)
	var calls int
	srv := pendingController(t, 0, &calls)
	defer srv.Close()
	var progress []string
	if _, _, _, err := resolveWaiting(srv.Client(), srv.URL, "dep1", nil, nil, func(s string) { progress = append(progress, s) }); err != nil {
		t.Fatal(err)
	}
	if len(progress) != 0 || len(*slept) != 0 || calls != 1 {
		t.Fatalf("progress=%q slept=%v calls=%d", progress, *slept, calls)
	}
}

func TestResolveWaitingStopsOnTheControllersRefusal(t *testing.T) {
	recordSleeps(t)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{"pending":[{"keys":["K"],"message":"a.example.lan: being issued"}],"retry_after":5}`))
			return
		}
		http.Error(w, "timed out after 10m0s waiting for certificate(s): a.example.lan: being issued", http.StatusUnprocessableEntity)
	}))
	defer srv.Close()

	_, _, _, err := resolveWaiting(srv.Client(), srv.URL, "dep1", nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "422") || !strings.Contains(err.Error(), "timed out") || calls != 2 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestResolveWaitingGivesUpWhenTheControllerNeverDoes(t *testing.T) {
	recordSleeps(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		// a give_up_at already long gone: the margin is one minute
		w.Write([]byte(`{"pending":[{"keys":["K"],"message":"x"}],"give_up_at":"2020-01-01T00:00:00Z"}`))
	}))
	defer srv.Close()
	_, _, _, err := resolveWaiting(srv.Client(), srv.URL, "dep1", nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "gave up waiting") {
		t.Fatalf("err = %v", err)
	}
}

func TestCertRetryIsKeptWithinReason(t *testing.T) {
	for seconds, want := range map[int]time.Duration{
		0: defaultCertRetry, -3: defaultCertRetry, 1: minCertRetry, 7: 7 * time.Second, 900: maxCertRetry,
	} {
		if got := certRetry(seconds); got != want {
			t.Errorf("certRetry(%d) = %v, want %v", seconds, got, want)
		}
	}
}

func TestRetryAfterHeaderIsUsedWhenTheBodyHasNone(t *testing.T) {
	slept := recordSleeps(t)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "11")
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{"pending":[]}`))
			return
		}
		w.Write([]byte(`{"env":{}}`))
	}))
	defer srv.Close()
	if _, _, _, err := resolveWaiting(srv.Client(), srv.URL, "dep1", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if len(*slept) != 1 || (*slept)[0] != 11*time.Second {
		t.Fatalf("slept %v", *slept)
	}
}
