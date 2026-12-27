// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// removedSettings did nothing. Each is named with what to use instead, because
// "field not found" does not say it.
var removedSettings = []struct{ path, instead string }{
	{"actions.require_approval", `remove it; "actions.mode: approve" is what asks for approval`},
	{"forge.github_app.private_key_ref", "use private_key_env, and give that variable the key from your Secret"},
	{"actions.revert_pr.forge.github_app.private_key_ref", "use private_key_env, and give that variable the key from your Secret"},
	{"telemetry.otlp_endpoint", `remove it; "telemetry.metrics_enabled: true" serves metrics on /metrics to scrape`},
}

// checkRemoved returns one error for every removed setting the file still has.
func checkRemoved(text []byte) error {
	var doc yaml.Node
	if yaml.Unmarshal(text, &doc) != nil || len(doc.Content) == 0 {
		return nil // the decoder reports what is wrong with the file
	}
	var errs []error
	for _, r := range removedSettings {
		if hasPath(doc.Content[0], strings.Split(r.path, ".")) {
			errs = append(errs, fmt.Errorf("%s was removed, it did nothing: %s", r.path, r.instead))
		}
	}
	return errors.Join(errs...)
}

func hasPath(n *yaml.Node, path []string) bool {
	if n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if n.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == path[0] && (len(path) == 1 || hasPath(n.Content[i+1], path[1:])) {
			return true
		}
	}
	return false
}
