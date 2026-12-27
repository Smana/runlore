// SPDX-License-Identifier: Apache-2.0

// Package mistral builds the model provider for the Mistral API, which speaks the
// OpenAI chat/completions protocol: it is the OpenAI-compatible client with Mistral's
// address.
package mistral

import (
	"cmp"

	"github.com/Smana/runlore/internal/model/openai"
)

// DefaultBaseURL is the public Mistral API.
const DefaultBaseURL = "https://api.mistral.ai/v1"

// New builds a client. baseURL may be empty (defaults to DefaultBaseURL); the other
// arguments are those of openai.New.
func New(baseURL, model, apiKey string, maxTokens int, effort string) *openai.Client {
	c := openai.New(cmp.Or(baseURL, DefaultBaseURL), model, apiKey, maxTokens, effort)
	// The API lists no stream_options and rejects fields it does not list; usage comes
	// on the last chunk anyway: https://docs.mistral.ai/api/endpoint/chat
	c.NoStreamOptions = true
	return c
}
