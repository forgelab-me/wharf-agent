// Services built from the repository (`build:` in the compose file) instead of
// pulled from a registry. The image stays on the host that built it: Wharf has
// no registry push and no separate build object, a deploy just builds what the
// compose file declares.
package main

import (
	"sort"

	"gopkg.in/yaml.v3"
)

// composeBuildPlan reads the (uninterpolated) compose document and says
// whether any service has a `build:` section, and which services have none and
// so come from a registry.
//
// `docker compose up` only builds an image that does not exist yet, so without
// a build step a changed Dockerfile or source file is never picked up. And a
// bare `pull` tries the registry for the image name of a buildable service,
// which is wrong for one that is only ever built here. Reading the document
// rather than asking Compose keeps this from needing the .env file, and a
// stack without any `build:` is left exactly as before.
//
// A service that gets its build from `extends` is not seen: it falls back to
// Compose's own "build if missing" behaviour, as before this existed.
func composeBuildPlan(content string) (hasBuild bool, pullable []string) {
	var doc struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return false, nil
	}
	for name, svc := range doc.Services {
		if b, ok := svc["build"]; ok && b != nil {
			hasBuild = true
			continue
		}
		pullable = append(pullable, name)
	}
	sort.Strings(pullable)
	return hasBuild, pullable
}
