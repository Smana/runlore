// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"net/url"

	"gopkg.in/yaml.v3"
)

// AlertmanagerSource is the sources.alertmanager block. Both fields are optional.
type AlertmanagerSource struct {
	URL      string `yaml:"url"`      // Alertmanager's base URL, read when RunLore starts leading
	Receiver string `yaml:"receiver"` // ask only for alerts routed to this receiver
}

// alertmanagerSourceKeys are the accepted keys. `enabled` does nothing (presence enables the
// source) but loaded before this block had keys, so it still does.
var alertmanagerSourceKeys = map[string]bool{"url": true, "receiver": true, "enabled": true}

// AlertmanagerSource decodes and checks sources.alertmanager. An absent block, or one that is
// not a mapping, is the zero value. No error repeats the URL: it may carry a password.
func (c *Config) AlertmanagerSource() (AlertmanagerSource, error) {
	var out AlertmanagerSource
	node, ok := c.Sources["alertmanager"]
	if !ok {
		return out, nil
	}
	var keys map[string]yaml.Node
	if node.Decode(&keys) != nil {
		return out, nil // `alertmanager: true` and the like only ever meant "on"
	}
	for k := range keys {
		if !alertmanagerSourceKeys[k] {
			return out, fmt.Errorf("sources.alertmanager: unknown key %q", k)
		}
	}
	if err := node.Decode(&out); err != nil {
		return out, fmt.Errorf("decode sources.alertmanager: %w", err)
	}
	if out.URL != "" {
		u, err := url.Parse(out.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return out, fmt.Errorf("sources.alertmanager.url must be an http(s) URL with a host")
		}
	}
	return out, nil
}
