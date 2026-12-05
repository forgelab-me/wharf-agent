package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	refsFileName    = "secrets.refs.yaml"
	encFileName     = "secrets.enc.yaml"
	maxSecretsFile  = 1 << 20
	maxResolveReply = 1 << 20
)

// readRepoFile reads a secrets file from the clone. Only a regular file
// counts: a symlink (which could point outside the clone) is refused.
func readRepoFile(path string) (data []byte, found bool, err error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file", info.Name())
	}
	if info.Size() > maxSecretsFile {
		return nil, false, fmt.Errorf("%s is larger than %d KiB", info.Name(), maxSecretsFile>>10)
	}
	data, err = os.ReadFile(path)
	return data, err == nil, err
}

// resolveViaController relays secrets.refs.yaml (and secrets.enc.yaml, if
// any) to the controller, which resolves every reference and returns the
// environment to deploy with. Scoped by deployment_id like decryptViaController.
// binary holds the keys whose value is the base64 of a file (a PKCS#12
// certificate) rather than text; nil when there is none.
func resolveViaController(client *http.Client, controllerURL, deploymentID string, refs, enc []byte) (env map[string]string, binary map[string]bool, notes []string, err error) {
	return resolveWaiting(client, controllerURL, deploymentID, refs, enc, nil)
}

const (
	// maxCertWait bounds how long the agent waits for certificates whatever the
	// controller says: the controller decides (give_up_at) and answers with a
	// refusal when its time is up, this only keeps a misbehaving one from
	// holding a deployment forever.
	maxCertWait       = 30 * time.Minute
	certWaitGrace     = time.Minute
	minCertRetry      = 2 * time.Second
	maxCertRetry      = 30 * time.Second
	defaultCertRetry  = 5 * time.Second
	maxPendingMessage = 400
)

// certWaitSleep is how the agent waits between two asks; a test replaces it.
var certWaitSleep = time.Sleep

// pendingAnswer is the controller's 202: certificates are being issued, ask
// again after retry_after, until give_up_at.
type pendingAnswer struct {
	Pending []struct {
		Keys    []string `json:"keys"`
		Message string   `json:"message"`
	} `json:"pending"`
	RetryAfter int    `json:"retry_after"`
	GiveUpAt   string `json:"give_up_at"`
}

// resolveWaiting is resolveViaController for a controller that may answer 202
// "a certificate is being issued": the deployment waits, as a pod waits for its
// Secret, and the same request is sent again until the controller answers for
// good. Nothing is written or started meanwhile. progress, if set, is told what
// the agent is waiting for (each time it changes) and when the wait ends.
func resolveWaiting(client *http.Client, controllerURL, deploymentID string, refs, enc []byte, progress func(string)) (env map[string]string, binary map[string]bool, notes []string, err error) {
	body, err := json.Marshal(struct {
		DeploymentID string `json:"deployment_id"`
		RefsBase64   string `json:"refs_base64"`
		EncBase64    string `json:"enc_base64"`
	}{
		DeploymentID: deploymentID,
		RefsBase64:   base64.StdEncoding.EncodeToString(refs),
		EncBase64:    base64.StdEncoding.EncodeToString(enc),
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("marshal resolve request: %w", err)
	}

	started := time.Now()
	deadline := started.Add(maxCertWait)
	lastMessage := ""
	for {
		env, binary, notes, pending, err := resolveOnce(client, controllerURL, body)
		if err != nil {
			return nil, nil, nil, err
		}
		if pending == nil {
			if lastMessage != "" && progress != nil {
				progress(fmt.Sprintf("certificate(s) ready after %s", time.Since(started).Round(time.Second)))
			}
			return env, binary, notes, nil
		}

		if t, err := time.Parse(time.RFC3339, pending.GiveUpAt); err == nil && t.Add(certWaitGrace).Before(deadline) {
			deadline = t.Add(certWaitGrace) // the controller answers for good at give_up_at; this is only a margin
		}
		message := pendingMessage(pending)
		if progress != nil && message != lastMessage {
			progress("waiting for certificate(s): " + message)
		}
		lastMessage = message
		if !time.Now().Before(deadline) {
			return nil, nil, nil, fmt.Errorf("gave up waiting for certificate(s) after %s: %s", time.Since(started).Round(time.Second), message)
		}
		certWaitSleep(certRetry(pending.RetryAfter))
	}
}

// resolveOnce sends the resolve request once. It returns the environment, or
// the controller's 202 when certificates are still being issued, or an error.
func resolveOnce(client *http.Client, controllerURL string, body []byte) (env map[string]string, binary map[string]bool, notes []string, pending *pendingAnswer, err error) {
	resp, err := client.Post(controllerURL+"/agent/resolve", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("POST /agent/resolve: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusAccepted {
		var p pendingAnswer
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxResolveReply)).Decode(&p); err != nil {
			return nil, nil, nil, nil, fmt.Errorf("decode pending response: %w", err)
		}
		if p.RetryAfter == 0 {
			if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
				p.RetryAfter = s
			}
		}
		return nil, nil, nil, &p, nil
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		return nil, nil, nil, nil, fmt.Errorf("controller refused (%d): %s", resp.StatusCode, b)
	}

	var out struct {
		Env    map[string]string `json:"env"`
		Binary []string          `json:"binary"`
		Notes  []string          `json:"notes"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResolveReply)).Decode(&out); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("decode resolve response: %w", err)
	}
	for _, key := range out.Binary {
		if binary == nil {
			binary = map[string]bool{}
		}
		binary[key] = true
	}
	return out.Env, binary, out.Notes, nil, nil
}

// pendingMessage is what the controller says it waits for, on one line.
func pendingMessage(p *pendingAnswer) string {
	parts := make([]string, 0, len(p.Pending))
	for _, it := range p.Pending {
		parts = append(parts, it.Message)
	}
	msg := strings.Join(strings.Fields(strings.Join(parts, "; ")), " ")
	if msg == "" {
		msg = "a certificate is being issued"
	}
	if len(msg) > maxPendingMessage {
		msg = msg[:maxPendingMessage] + "..."
	}
	return msg
}

// certRetry is how long to wait before asking again: what the controller said,
// kept within reason.
func certRetry(seconds int) time.Duration {
	d := time.Duration(seconds) * time.Second
	switch {
	case d <= 0:
		return defaultCertRetry
	case d < minCertRetry:
		return minCertRetry
	case d > maxCertRetry:
		return maxCertRetry
	}
	return d
}
