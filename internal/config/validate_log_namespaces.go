// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"regexp"

	"github.com/Smana/runlore/internal/logs"
)

var (
	logFieldName  = regexp.MustCompile(`^[a-zA-Z_@][a-zA-Z0-9_.@/-]*$`)
	lokiLabelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// validateLogNamespaces refuses a namespace limit that could not be enforced as written.
func (c *Config) validateLogNamespaces() error {
	if c.Investigation.LogNamespaces == nil {
		return nil
	}
	for _, ns := range c.Investigation.LogNamespaces {
		if !logs.ValidNamespace(ns) {
			return fmt.Errorf("investigation.log_namespaces: %q is not a namespace name (patterns are not supported)", ns)
		}
	}
	field := c.Logs.Fields.NamespaceField // empty takes the provider's default
	if field != "" && (!logFieldName.MatchString(field) || c.Logs.Provider == LogsProviderLoki && !lokiLabelName.MatchString(field)) {
		return fmt.Errorf("investigation.log_namespaces needs a namespace field: logs.fields.namespace_field %q is not one", field)
	}
	return nil
}
