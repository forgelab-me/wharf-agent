// Stacks made of several compose files (`docker compose -f a -f b`), and the
// single document the agent reports to the controller for them. Cf.
// ARCHITECTURE.md, "Plusieurs fichiers compose et services ignorés".
package main

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// composeFiles lists the compose files of a command, in the order docker
// compose receives them. An older controller sends compose_path only.
func composeFiles(cmd commandResponse) []string {
	if len(cmd.ComposePaths) > 0 {
		return cmd.ComposePaths
	}
	if cmd.ComposePath == "" {
		return nil
	}
	return []string{cmd.ComposePath}
}

// composeFileArgs is the `-f a -f b` part of a docker compose command line.
func composeFileArgs(files []string) []string {
	args := make([]string, 0, 2*len(files))
	for _, f := range files {
		args = append(args, "-f", f)
	}
	return args
}

// mergeComposeFiles builds the document the controller reads the services'
// images, labels and ${VAR} references from. One file comes back unchanged,
// so a stack with a single file behaves exactly as before. Several are merged
// the way Compose does for the parts that matter here: maps are merged
// recursively, later scalars replace earlier ones, and a service's labels (a
// map or a list of "k=v") are merged key by key. Any other list is replaced, not
// appended: an approximation, good enough to read an image or a label from and
// never used to deploy, which is left to docker compose itself. Nothing is
// interpolated, so no secret value can end up in it.
func mergeComposeFiles(contents []string) (string, error) {
	if len(contents) == 1 {
		return contents[0], nil
	}
	merged := map[string]any{}
	for i, content := range contents {
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
			return "", fmt.Errorf("compose file %d: %w", i+1, err)
		}
		normalizeServiceLabels(doc)
		mergeMaps(merged, doc)
	}
	out, err := yaml.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("merge compose files: %w", err)
	}
	return string(out), nil
}

func mergeMaps(dst, src map[string]any) {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				mergeMaps(dm, sm)
				continue
			}
			// copy, so a later file never edits the map of an earlier one
			cp := map[string]any{}
			mergeMaps(cp, sm)
			dst[k] = cp
			continue
		}
		dst[k] = v
	}
}

// normalizeServiceLabels turns every service's list-form labels into a map.
func normalizeServiceLabels(doc map[string]any) {
	services, _ := doc["services"].(map[string]any)
	for _, s := range services {
		svc, ok := s.(map[string]any)
		if !ok {
			continue
		}
		list, ok := svc["labels"].([]any)
		if !ok {
			continue
		}
		labels := map[string]any{}
		for _, item := range list {
			if s, ok := item.(string); ok {
				k, v, _ := strings.Cut(s, "=")
				labels[strings.TrimSpace(k)] = v
			}
		}
		svc["labels"] = labels
	}
}
