//go:build integration

// The S3 destination against a real S3 gateway (versitygw) and a real Docker
// daemon. Nothing to configure: the test starts its own gateway.
//
//	go test -tags integration -run IntegrationS3 -v .
//
// It needs the docker CLI and the Docker socket, and creates (then removes)
// containers and volumes named wharf-it-*. The gateway is reached by the IP
// of its container on Docker's default bridge, which is where the restic
// helpers run.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	itGateway   = "wharf-it-vgw"
	itAccessKey = "wharf-it-key"
	itSecretKey = "wharf-it-secret-0123456789"
)

// startGateway runs versitygw on a posix backend inside the container's own
// filesystem. With tls it waits for a certificate (made for the container's IP,
// known only once it runs) before it starts serving.
func startGateway(t *testing.T, tls bool) (endpoint, caPEM string) {
	t.Helper()
	exec.Command("docker", "rm", "-fv", itGateway).Run()
	t.Cleanup(func() { exec.Command("docker", "rm", "-fv", itGateway).Run() })

	args := []string{"run", "-d", "--name", itGateway, "-e", "ROOT_ACCESS_KEY=" + itAccessKey, "-e", "ROOT_SECRET_KEY=" + itSecretKey, "-v", "/side", "-v", "/data"}
	scheme := "http"
	if tls {
		scheme = "https"
		wait := `while [ ! -s /tls/key.pem ]; do sleep 0.2; done; exec /usr/local/bin/docker-entrypoint.sh --cert /tls/cert.pem --key /tls/key.pem --port :7070 posix --sidecar /side /data`
		args = append(args, "-v", "/tls", "--entrypoint", "sh", "ghcr.io/versity/versitygw:latest", "-c", wait)
	} else {
		args = append(args, "ghcr.io/versity/versitygw:latest", "--port", ":7070", "posix", "--sidecar", "/side", "/data")
	}
	sh(t, args...)

	ip := sh(t, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", itGateway)
	if net.ParseIP(ip) == nil {
		t.Fatalf("the gateway has no IP: %q", ip)
	}
	if tls {
		caPEM = writeGatewayCertificate(t, ip)
	}
	// wait until it answers (any HTTP answer, even a refusal, means it listens)
	deadline := time.Now().Add(40 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", ip+":7070", time.Second)
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			logs, _ := exec.Command("docker", "logs", itGateway).CombinedOutput()
			t.Skipf("the gateway does not answer on %s:7070 from here (is the bridge reachable from the test?): %v\n%s", ip, err, logs)
		}
		time.Sleep(300 * time.Millisecond)
	}
	return scheme + "://" + ip + ":7070", caPEM
}

// writeGatewayCertificate makes a self-signed certificate for ip, copies it into
// the waiting gateway and returns it as PEM: it is its own CA.
func writeGatewayCertificate(t *testing.T, ip string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "wharf-it-gateway"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true, IPAddresses: []net.IP{net.ParseIP(ip)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "cert.pem"), []byte(certPEM), 0o644)
	os.WriteFile(filepath.Join(dir, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o644)
	// the key last: the gateway waits for it
	sh(t, "cp", filepath.Join(dir, "cert.pem"), itGateway+":/tls/cert.pem")
	sh(t, "cp", filepath.Join(dir, "key.pem"), itGateway+":/tls/key.pem")
	return certPEM
}

func s3Dest(endpoint string) backupDestination {
	return backupDestination{Kind: "s3", Endpoint: endpoint, Bucket: "wharf-it-bucket", Subdir: "prod",
		AccessKey: itAccessKey, SecretKey: itSecretKey, RepoDir: "host1", RepoPassword: "it-repo-password"}
}

func quickTest(t *testing.T, ctx context.Context, dest backupDestination, id string) testResult {
	t.Helper()
	out, err := backupTest(ctx, backupRequest{Dest: dest, HostTag: "wharf-host1"}, id)
	if err != nil {
		t.Fatalf("backupTest: %v", err)
	}
	var tr testResult
	if err := json.Unmarshal(out, &tr); err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestIntegrationS3BackupAndRestore(t *testing.T) {
	endpoint, _ := startGateway(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	dest := s3Dest(endpoint)

	src, restored := "wharf-it-s3-src", "wharf-it-s3-restored"
	cleanup := func() { exec.Command("docker", "volume", "rm", "-f", src, restored).Run() }
	cleanup()
	defer cleanup()
	sh(t, "volume", "create", src)
	sh(t, "run", "--rm", "-v", src+":/d", "alpine", "sh", "-c",
		`mkdir -p /d/sub && echo alpha > /d/a.txt && head -c 3000000 /dev/urandom > /d/sub/big.bin && echo beta > "/d/sub/with space.txt"`)
	base := backupRequest{Dest: dest, HostTag: "wharf-host1", Volumes: []string{src}}

	// 1. the bucket does not exist yet: said in seconds, not after restic's 15 minutes of retries
	began := time.Now()
	tr := quickTest(t, ctx, dest, "it-s3-nobucket")
	if tr.Initialized || !strings.Contains(tr.Message, "bucket does not exist") {
		t.Fatalf("before the bucket exists: %+v", tr)
	}
	if took := time.Since(began); took > 60*time.Second {
		t.Errorf("took %s: a missing bucket must be reported fast", took)
	}

	// 2. initializing creates the bucket and the repository; a second init is refused
	if _, err := backupInit(ctx, base, "it-s3-init1"); err != nil {
		t.Fatalf("init: %v", err)
	}
	if _, err := backupInit(ctx, base, "it-s3-init2"); err == nil || !strings.Contains(err.Error(), "already") {
		t.Errorf("a second init must be refused: %v", err)
	}
	tr = quickTest(t, ctx, dest, "it-s3-test")
	if !tr.Mounted || !tr.Writable || !tr.Initialized || tr.Message != "" {
		t.Fatalf("after init: %+v", tr)
	}

	// the objects are where restic puts them, as plain files of the gateway's bucket
	inBucket := func(want ...string) {
		t.Helper()
		listing := sh(t, "exec", itGateway, "ls", "/data/wharf-it-bucket/prod/host1")
		for _, w := range want {
			if !strings.Contains(listing, w) {
				t.Errorf("the repository lacks %q in the bucket: %s", w, listing)
			}
		}
	}
	inBucket("config", "keys")

	// 3. a wrong secret key: refused quickly, in words, and never echoed
	bad := dest
	bad.SecretKey = "definitely-not-the-secret"
	began = time.Now()
	tr = quickTest(t, ctx, bad, "it-s3-badsecret")
	if tr.Initialized || !strings.Contains(tr.Message, "refused the secret key") || strings.Contains(tr.Message, bad.SecretKey) {
		t.Errorf("a wrong secret key: %+v", tr)
	}
	if took := time.Since(began); took > 60*time.Second {
		t.Errorf("took %s: a wrong key must be reported fast", took)
	}
	bad = dest
	bad.AccessKey = "no-such-access-key"
	if tr = quickTest(t, ctx, bad, "it-s3-badkey"); !strings.Contains(tr.Message, "does not know this access key") {
		t.Errorf("a wrong access key: %+v", tr)
	}
	// a wrong repository password is a different message from a wrong key
	bad = dest
	bad.RepoPassword = "not-the-repo-password"
	if tr = quickTest(t, ctx, bad, "it-s3-badrepopw"); !strings.Contains(tr.Message, "repository password is wrong") || strings.Contains(tr.Message, bad.RepoPassword) {
		t.Errorf("a wrong repository password: %+v", tr)
	}
	// nothing listening
	bad = dest
	bad.Endpoint = strings.Replace(endpoint, ":7070", ":7071", 1)
	if tr = quickTest(t, ctx, bad, "it-s3-closed"); tr.Initialized || tr.Message == "" {
		t.Errorf("an endpoint nothing listens on: %+v", tr)
	}

	// 4. back up, then change one small file and back up again: only the change is stored
	run := func(id string, mutate func(*backupRequest)) runReport {
		req := base
		req.RunID, req.Mode = id, "live"
		if mutate != nil {
			mutate(&req)
		}
		return executeRun(ctx, req, false)
	}
	r1 := run("it-s3-run1", nil)
	if r1.Status != "success" || len(r1.Volumes) != 1 || r1.Volumes[0].SnapshotID == "" || r1.Volumes[0].DataAdded < 3_000_000 {
		t.Fatalf("first backup: %+v", r1)
	}
	t.Logf("first backup: %+v", r1.Volumes[0])
	inBucket("data", "index", "snapshots")
	sh(t, "run", "--rm", "-v", src+":/d", "alpine", "sh", "-c", `echo gamma > /d/c.txt`)
	r2 := run("it-s3-run2", func(r *backupRequest) { r.Retention = retentionPolicy{KeepLast: 1} })
	if r2.Status != "success" || r2.Volumes[0].DataAdded > 100_000 || r2.Volumes[0].Retention != "kept 1, removed 1" {
		t.Fatalf("second backup: %+v", r2)
	}

	// 5. the repository lists one snapshot of this volume
	qreq := base
	qreq.Volume = src
	out, err := backupSnapshots(ctx, qreq, "it-s3-snaps")
	if err != nil {
		t.Fatalf("snapshots: %v", err)
	}
	var listed struct{ Snapshots []resticSnapshot }
	json.Unmarshal(out, &listed)
	if len(listed.Snapshots) != 1 || listed.Snapshots[0].Hostname != "wharf-host1" {
		t.Fatalf("snapshots: %s", out)
	}

	// 6. restore into a new volume and compare every file
	rreq := base
	rreq.RunID, rreq.Snapshot, rreq.Volume, rreq.NewVolume = "it-s3-restore", listed.Snapshots[0].ID, src, restored
	if rr := executeRun(ctx, rreq, true); rr.Status != "success" || rr.Restored != restored {
		t.Fatalf("restore: %+v", rr)
	}
	sum := func(vol string) string {
		return sh(t, "run", "--rm", "-v", vol+":/d:ro", "alpine", "sh", "-c", `cd /d && find . -type f -exec sha256sum {} + | sort -k2`)
	}
	if a, b := sum(src), sum(restored); a != b {
		t.Errorf("the restored volume differs:\n%s\n---\n%s", a, b)
	}

	// 7. nothing is left behind, and an S3 run never created a share volume
	if left := sh(t, "ps", "-aq", "--filter", "label="+backupLabel); left != "" {
		t.Errorf("helper containers left behind: %s", left)
	}
	if left := sh(t, "volume", "ls", "-q", "--filter", "label="+backupLabel); left != "" {
		t.Errorf("volumes left behind: %s", left)
	}
}

func TestIntegrationS3OverTLSWithAPrivateCA(t *testing.T) {
	endpoint, ca := startGateway(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dest := s3Dest(endpoint)

	// without the CA, restic does not trust the gateway: said in words, quickly
	began := time.Now()
	tr := quickTest(t, ctx, dest, "it-s3-tls-noca")
	if tr.Initialized || !strings.Contains(tr.Message, "x509") {
		t.Fatalf("an unknown CA must be refused: %+v", tr)
	}
	if took := time.Since(began); took > 60*time.Second {
		t.Errorf("took %s", took)
	}

	// with it, the whole path works
	dest.CAPEM = ca
	base := backupRequest{Dest: dest, HostTag: "wharf-host1"}
	if _, err := backupInit(ctx, base, "it-s3-tls-init"); err != nil {
		t.Fatalf("init over TLS: %v", err)
	}
	if tr = quickTest(t, ctx, dest, "it-s3-tls-test"); !tr.Initialized || tr.Message != "" {
		t.Fatalf("over TLS: %+v", tr)
	}
	out, err := backupSnapshots(ctx, base, "it-s3-tls-snaps")
	if err != nil {
		t.Fatalf("snapshots over TLS: %v", err)
	}
	if !strings.Contains(string(out), `"snapshots"`) {
		t.Errorf("snapshots: %s", out)
	}
}
