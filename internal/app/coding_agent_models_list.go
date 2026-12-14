package app

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"mmhotline/internal/triageagent"
)

// The daily and by-hand sign-in check of an API key asks the vendor's models
// list, which costs nothing and proves the key, instead of running the
// coding agent: docs/changing-mmhotline/design/triage-agent.md#the-daily-sign-in-check.

// codingAgentVendorSpec describes one coding agent vendor's API-key models
// list probe and human-readable vendor name.
type codingAgentVendorSpec struct {
	vendor        string
	defaultBase   string
	fakePath      string
	modelsPath    []string
	setAuthHeader func(req *http.Request, credential string)
}

func setBearerAuthHeader(req *http.Request, credential string) {
	req.Header.Set("Authorization", "Bearer "+credential)
}

func setAnthropicAuthHeader(req *http.Request, credential string) {
	req.Header.Set("x-api-key", credential)
	req.Header.Set("anthropic-version", anthropicAPIVersion)
}

func setGeminiAuthHeader(req *http.Request, credential string) {
	req.Header.Set("x-goog-api-key", credential)
}

var codingAgentVendorSpecs = map[string]codingAgentVendorSpec{
	"claude_code": {
		vendor:        "Anthropic",
		defaultBase:   "https://api.anthropic.com",
		fakePath:      "/anthropic",
		modelsPath:    []string{"v1", "models"},
		setAuthHeader: setAnthropicAuthHeader,
	},
	"codex": {
		vendor:        "OpenAI",
		defaultBase:   "https://api.openai.com",
		fakePath:      "/openai",
		modelsPath:    []string{"v1", "models"},
		setAuthHeader: setBearerAuthHeader,
	},
	"gemini": {
		vendor:        "Google",
		defaultBase:   "https://generativelanguage.googleapis.com",
		fakePath:      "/gemini",
		modelsPath:    []string{"v1beta", "models"},
		setAuthHeader: setGeminiAuthHeader,
	},
	"grok": {
		vendor:        "xAI",
		defaultBase:   "https://api.x.ai",
		fakePath:      "/xai",
		modelsPath:    []string{"v1", "models"},
		setAuthHeader: setBearerAuthHeader,
	},
}

func codingAgentVendorName(codingAgent string) string {
	if spec, ok := codingAgentVendorSpecs[codingAgent]; ok {
		return spec.vendor
	}
	return codingAgentTitle(codingAgent)
}

// codingAgentAPIBaseURLs are the vendors' API addresses the API-key sign-in
// check asks, by coding agent. With the development fake sending services
// (MMHOTLINE_FAKE_SENDING_SERVICES_URL), the check asks their stand-ins
// instead, as every other outside service does; package tests set their own.
func codingAgentAPIBaseURLs(fakeSendingServicesURL string) map[string]string {
	urls := make(map[string]string, len(codingAgentVendorSpecs))
	for name, spec := range codingAgentVendorSpecs {
		if fakeSendingServicesURL != "" {
			urls[name] = fakeSendingServicesURL + spec.fakePath
		} else {
			urls[name] = spec.defaultBase
		}
	}
	return urls
}

// modelsListCheckTimeLimit ends an API-key sign-in check. A models list
// answers within about a second; 30 seconds allows a slow network and
// still frees the one triage run soon.
const modelsListCheckTimeLimit = 30 * time.Second

// anthropicAPIVersion is the anthropic-version header Anthropic's API
// requires on every request; 2023-06-01 is the version Anthropic's
// documentation gives for the models list.
const anthropicAPIVersion = "2023-06-01"

// checksSignInWithModelsList says whether a run is an API key's sign-in
// check, which asks the models list instead of the coding agent. Other
// credential types sign in through the coding agent, so their check runs
// the setup test's prompt; the setup test itself always runs the prompt,
// because it also tests the model and the reasoning effort.
func checksSignInWithModelsList(purpose, credentialType string) bool {
	return signInCheckPurpose(purpose) && credentialType == "api_key"
}

// checkAPIKeyWithModelsList asks the coding agent's vendor for its models
// list with the request's API key and returns the check's end as a run's
// final event: finished when the vendor answers 200, failed with a plain
// reason otherwise. The reason never shows the key: MMHotline sends the key
// only in a header and reads nothing of the answer but its status.
func (a *App) checkAPIKeyWithModelsList(ctx context.Context, request triageagent.Request) triageagent.Event {
	spec, knownSpec := codingAgentVendorSpecs[request.CodingAgent]
	base, knownBase := a.triageAgent.codingAgentAPIBaseURLs[request.CodingAgent]
	if !knownSpec || !knownBase {
		return triageagent.Event{Event: "failed", Reason: "MMHotline knows no models list for the coding agent " + request.CodingAgent + "."}
	}
	vendor := spec.vendor
	address, err := url.JoinPath(base, spec.modelsPath...)
	if err != nil {
		return triageagent.Event{Event: "failed", Reason: "MMHotline could not make the address of " + vendor + "'s models list."}
	}
	ctx, cancel := context.WithTimeout(ctx, modelsListCheckTimeLimit)
	defer cancel()
	ask, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return triageagent.Event{Event: "failed", Reason: "MMHotline could not ask " + vendor + "'s models list at " + address + "."}
	}
	spec.setAuthHeader(ask, request.Credential)
	// A redirect is answered, never followed: following one would send the
	// key's header to whatever address the answer names.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	answer, err := client.Do(ask)
	if err != nil {
		return triageagent.Event{Event: "failed", Reason: "MMHotline could not reach " + vendor + "'s models list at " + address + ": " + err.Error()}
	}
	answer.Body.Close()
	if answer.StatusCode == http.StatusOK {
		return triageagent.Event{Event: "finished", Answer: vendor + "'s models list at " + address + " answered 200 OK to the API key, so the key works."}
	}
	why := ""
	switch answer.StatusCode {
	case http.StatusUnauthorized:
		why = ": the API key is wrong, or was deleted or disabled"
	case http.StatusForbidden:
		why = ": the API key may not use the API"
	case http.StatusTooManyRequests:
		why = ": the account is over its rate limit or out of credit"
	}
	return triageagent.Event{Event: "failed", Reason: vendor + "'s models list at " + address + " answered " + answer.Status + why + "."}
}
