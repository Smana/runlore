// SPDX-License-Identifier: Apache-2.0

package alertmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/Smana/runlore/internal/config"
	"github.com/Smana/runlore/internal/httpx"
	"github.com/Smana/runlore/internal/investigate"
)

// Config is the sources.alertmanager block. Both fields are optional. It is declared in
// internal/config, which checks it at load and cannot import this package.
type Config = config.AlertmanagerSource

// maxBody caps the answer of /api/v2/alerts.
const maxBody = 16 << 20

// Firing returns the alerts that are active, not silenced and not inhibited. A transport
// error, a status other than 200 and a malformed body are errors: never an empty list.
// A non-empty receiver limits the answer to the alerts routed to it. The requests carry no
// GroupKey: the API has none.
func Firing(ctx context.Context, hc *http.Client, baseURL, receiver string) ([]investigate.Request, error) {
	q := url.Values{"active": {"true"}, "silenced": {"false"}, "inhibited": {"false"}}
	if receiver != "" {
		q.Set("receiver", "^"+regexp.QuoteMeta(receiver)+"$")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/v2/alerts?"+q.Encode(), nil)
	if err != nil {
		// Not wrapped: a parse error can quote part of the URL, password included.
		return nil, errors.New("alertmanager: invalid url")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("alertmanager: %w", httpx.SanitizeURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("alertmanager: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("alertmanager: read: %w", err)
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("alertmanager: response over %d bytes", maxBody)
	}
	// Not amAlert: the API's status is an object, the webhook's a string.
	var alerts []struct {
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
		StartsAt    string            `json:"startsAt"`
		Fingerprint string            `json:"fingerprint"`
	}
	if err := json.Unmarshal(body, &alerts); err != nil {
		return nil, fmt.Errorf("alertmanager: malformed response: %w", err)
	}
	if alerts == nil {
		return nil, errors.New("alertmanager: malformed response: not a list")
	}
	out := make([]investigate.Request, 0, len(alerts))
	for _, a := range alerts {
		out = append(out, requestFrom(amAlert{
			Labels: a.Labels, Annotations: a.Annotations, StartsAt: a.StartsAt, Fingerprint: a.Fingerprint,
		}, ""))
	}
	return out, nil
}
