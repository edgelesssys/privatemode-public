// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

// Package tool runs the web search tool loop for Privatemode chat clients.
package tool

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/edgelesssys/continuum/internal/oss/persist"
	"github.com/edgelesssys/continuum/internal/oss/websearch"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const searchTool = `[{"type":"function","function":{
	"name":"web_search",
	"description":"Search the web for current information. Use only public search terms. Cite the pages you use as markdown links.",
	"parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}
}}]`

// Bound both Exa requests and the number of additional billable model turns.
const maxSearches = 4

type searchCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type searchMessage struct {
	Role      string       `json:"role"`
	Content   string       `json:"content"`
	Reasoning string       `json:"reasoning,omitempty"`
	Calls     []searchCall `json:"tool_calls"`
}

// Forward writes the upstream response to w. Transport errors may be returned
// directly by the SDK or written as HTTP responses by the proxy.
type Forward func(w http.ResponseWriter, r *http.Request) error

// Run handles a request with web_search_options. Only the client configuration
// can enable search. The complete callback sends each chat through the encrypted
// transport. The search callback receives the query, result limit and Bearer authentication.
func Run(w http.ResponseWriter, r *http.Request, body []byte, enabled bool, complete, search Forward) error {
	chat, maxResults := prepareChat(w, r, body, enabled)
	if chat == nil {
		return nil
	}
	remaining := maxSearches
	for {
		body, err := json.Marshal(chat)
		if err != nil {
			return err
		}
		persist.SetBody(r, body)
		if maxResults == 0 || remaining == 0 {
			return complete(w, r)
		}
		turn := searchTurn{
			toolResponse: toolResponse{header: make(http.Header), maxBytes: constants.MaxUnaryResponseBodyBytes},
			client:       w,
		}
		if err := complete(&turn, r); err != nil {
			return err
		}
		message, ok := turn.toolMessage(r)
		if !ok {
			return nil
		}
		// A single assistant turn can ask for more searches than we have left.
		// Keep only calls that will have a matching tool result in the history.
		message.Calls = message.Calls[:min(remaining, len(message.Calls))]
		queries, ok := searchQueries(message.Calls)
		if !ok {
			forwarder.HTTPError(w, r, http.StatusBadGateway, "model did not return valid web search calls")
			return nil
		}
		messages := []any{message}
		for i, query := range queries {
			results, err := runSearch(r, websearch.SearchRequest{Query: query, MaxResults: maxResults}, search)
			if err != nil {
				return err
			}
			if !results.ok(w, r) {
				return nil
			}
			if !gjson.ValidBytes(results.body.Bytes()) || !gjson.GetBytes(results.body.Bytes(), "results").IsArray() {
				forwarder.HTTPError(w, r, http.StatusBadGateway, "invalid web search response")
				return nil
			}
			messages = append(messages, map[string]string{"role": "tool", "tool_call_id": message.Calls[i].ID, "content": results.body.String()})
		}
		for _, msg := range messages {
			updated, err := sjson.SetBytes(chat["messages"], "-1", msg)
			if err != nil {
				return err
			}
			chat["messages"] = updated
		}
		remaining -= len(queries)
		if remaining == 0 {
			chat["tool_choice"] = json.RawMessage(`"none"`)
		}
	}
}

func prepareChat(w http.ResponseWriter, r *http.Request, body []byte, enabled bool) (map[string]json.RawMessage, int) {
	var chat map[string]json.RawMessage
	if err := json.Unmarshal(body, &chat); err != nil {
		forwarder.HTTPError(w, r, http.StatusBadRequest, "invalid chat request")
		return nil, 0
	}
	options := gjson.ParseBytes(chat["web_search_options"])
	delete(chat, "web_search_options")
	if options.Type == gjson.Null {
		return chat, 0
	}
	if !enabled {
		forwarder.HTTPError(w, r, http.StatusBadRequest, "experimental web search is disabled for this client")
		return nil, 0
	}
	if !options.IsObject() || r.URL.Path != constants.OpenAIChatCompletionsEndpoint {
		forwarder.HTTPError(w, r, http.StatusBadRequest, "web_search_options must be an object on a chat completions request")
		return nil, 0
	}
	maxResults, err := websearch.ParseOptions(options)
	if err != nil {
		forwarder.HTTPError(w, r, http.StatusBadRequest, "web_search_options.%v", err)
		return nil, 0
	}
	if len(gjson.ParseBytes(chat["tools"]).Array()) != 0 {
		forwarder.HTTPError(w, r, http.StatusBadRequest, "web_search_options cannot be combined with tools")
		return nil, 0
	}
	if n := gjson.ParseBytes(chat["n"]); n.Type != gjson.Null && n.Raw != "1" {
		forwarder.HTTPError(w, r, http.StatusBadRequest, "web search requires a single completion")
		return nil, 0
	}
	chat["tools"] = json.RawMessage(searchTool)
	chat["tool_choice"] = json.RawMessage(`"auto"`)
	return chat, maxResults
}

// Validate the whole batch before sending any query outside the encrypted chat.
// Tool arguments cannot override the caller's search options.
func searchQueries(calls []searchCall) ([]string, bool) {
	queries := make([]string, len(calls))
	seen := make(map[string]bool)
	for i, call := range calls {
		if call.ID == "" || seen[call.ID] || call.Type != "function" || call.Function.Name != "web_search" {
			return nil, false
		}
		seen[call.ID] = true
		var args struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil || strings.TrimSpace(args.Query) == "" {
			return nil, false
		}
		queries[i] = args.Query
	}
	return queries, true
}

// Search uses transport TLS only. Build a fresh request so the chat and
// arbitrary tool arguments never go to the gateway.
func runSearch(r *http.Request, query websearch.SearchRequest, send Forward) (*toolResponse, error) {
	data, err := json.Marshal(query)
	if err != nil {
		return nil, err
	}
	search, err := http.NewRequestWithContext(r.Context(), http.MethodPost, websearch.Endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	search.Header.Set("Content-Type", "application/json")
	search.Header.Set("Authorization", r.Header.Get("Authorization"))
	results := &toolResponse{header: make(http.Header), maxBytes: 1 << 20}
	return results, send(results, search)
}

// toolResponse buffers a model turn or search result. Errors go to the caller
// with their rate limit headers.
type toolResponse struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	maxBytes int
	tooLarge bool
}

func (t *toolResponse) Header() http.Header    { return t.header }
func (t *toolResponse) WriteHeader(status int) { t.status = status }
func (t *toolResponse) Flush()                 {}

func (t *toolResponse) Write(b []byte) (int, error) {
	if t.tooLarge || t.body.Len()+len(b) > t.maxBytes {
		t.tooLarge = true
		return len(b), nil
	}
	return t.body.Write(b)
}

func (t *toolResponse) ok(w http.ResponseWriter, r *http.Request) bool {
	if t.tooLarge {
		forwarder.HTTPError(w, r, http.StatusBadGateway, "web search response too large")
		return false
	}
	if t.status != http.StatusOK {
		_ = forwarder.SendResponse(w, &forwarder.UnaryResponse{StatusCode: t.status, Header: t.header, Body: t.body.Bytes()})
		return false
	}
	return true
}
