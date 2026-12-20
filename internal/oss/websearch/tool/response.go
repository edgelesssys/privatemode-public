// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

package tool

import (
	"encoding/json"
	"maps"
	"net/http"
	"strings"

	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/edgelesssys/continuum/internal/oss/openai"
	"github.com/edgelesssys/continuum/internal/oss/sse"
	"github.com/edgelesssys/continuum/internal/oss/websearch"
)

// searchTurn receives one decrypted completion. A role or reasoning delta can
// precede either a tool call or an answer, so wait for content before flushing.
type searchTurn struct {
	toolResponse
	client    http.ResponseWriter
	streaming bool
	started   bool
	pending   []byte
	invalid   bool
	done      bool
	finish    string
	message   searchMessage
	reasoning strings.Builder
	content   strings.Builder
	arguments [maxSearches]strings.Builder
}

func (t *searchTurn) WriteHeader(status int) {
	t.status = status
	t.streaming = status == http.StatusOK && strings.HasPrefix(t.header.Get("Content-Type"), "text/event-stream")
}

func (t *searchTurn) Write(p []byte) (int, error) {
	if !t.streaming {
		return t.toolResponse.Write(p)
	}
	t.pending = append(t.pending, p...)
	remaining := t.pending
	for len(remaining) > 0 {
		n, raw, _ := sse.ScanEvents(remaining, false)
		if n > constants.MaxSSEEventBytes || (n == 0 && len(remaining) > constants.MaxSSEEventBytes) {
			t.tooLarge = true
			t.pending = nil
			return len(p), nil
		}
		if n == 0 {
			break
		}
		remaining = remaining[n:]
		if t.invalid || t.tooLarge {
			continue
		}
		event := sse.ParseEvent(raw)
		if event.Dispatches() && !t.accumulate(event.FullData()) {
			t.invalid = true
			continue
		}
		if len(t.message.Calls) > 0 {
			// Suppress tool deltas, their usage chunk and the intermediate [DONE].
			continue
		}
		if !t.started {
			if t.content.Len() == 0 {
				_, _ = t.toolResponse.Write(raw)
				continue
			}
			maps.Copy(t.client.Header(), t.header)
			t.client.WriteHeader(t.status)
			t.started = true
			if _, err := t.body.WriteTo(t.client); err != nil {
				return 0, err
			}
		}
		if _, err := t.client.Write(raw); err != nil {
			return 0, err
		}
	}
	t.pending = append(t.pending[:0], remaining...)
	return len(p), nil
}

// Calls can arrive interleaved, with JSON arguments split across deltas.
func (t *searchTurn) accumulate(data []byte) bool {
	if t.done {
		return false
	}
	if openai.IsStreamDone(data) {
		t.done = true
		return true
	}
	var chunk struct {
		Choices []struct {
			Delta struct {
				Role      string `json:"role"`
				Content   string `json:"content"`
				Reasoning string `json:"reasoning"`
				Calls     []struct {
					Index int `json:"index"`
					searchCall
				} `json:"tool_calls"`
			} `json:"delta"`
			Finish string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &chunk); err != nil || len(chunk.Choices) > 1 {
		return false
	}
	if len(chunk.Choices) == 0 {
		return true // Usage-only chunk.
	}
	choice := chunk.Choices[0]
	if choice.Delta.Role != "" && choice.Delta.Role != "assistant" {
		return false
	}
	t.finish = choice.Finish
	t.reasoning.WriteString(choice.Delta.Reasoning)
	t.content.WriteString(choice.Delta.Content)
	if t.reasoning.Len()+t.content.Len() > constants.MaxUnaryResponseBodyBytes {
		return false
	}
	for _, part := range choice.Delta.Calls {
		if part.Index >= maxSearches && len(t.message.Calls) == maxSearches {
			continue
		}
		if part.Index < 0 || part.Index > len(t.message.Calls) {
			return false
		}
		if part.Index == len(t.message.Calls) {
			t.message.Calls = append(t.message.Calls, searchCall{})
		}
		call := &t.message.Calls[part.Index]
		if part.ID != "" {
			call.ID = part.ID
		}
		if part.Type != "" {
			call.Type = part.Type
		}
		call.Function.Name += part.Function.Name
		t.arguments[part.Index].WriteString(part.Function.Arguments)
		if len(call.Function.Name) > len("web_search") || t.arguments[part.Index].Len() > websearch.MaxRequestBytes {
			return false
		}
	}
	return true
}

func (t *searchTurn) Flush() {
	if t.started {
		_ = http.NewResponseController(t.client).Flush()
	}
}

// toolMessage returns the assistant message for a follow-up, or delivers the
// response unchanged when the model answered directly.
func (t *searchTurn) toolMessage(r *http.Request) (searchMessage, bool) {
	if !t.ok(t.client, r) {
		return searchMessage{}, false
	}
	if t.streaming {
		// Some backends end the stream immediately after the [DONE] marker.
		if len(t.pending) > 0 {
			event := sse.ParseEvent(t.pending)
			if openai.IsStreamDone(event.FullData()) {
				if _, err := t.Write([]byte("\n\n")); err != nil {
					return searchMessage{}, false
				}
			}
		}
		t.invalid = t.invalid || len(t.pending) > 0 || !t.done
		t.message.Role = "assistant"
		t.message.Reasoning = t.reasoning.String()
		t.message.Content = t.content.String()
		for i := range t.message.Calls {
			t.message.Calls[i].Function.Arguments = t.arguments[i].String()
		}
	} else {
		var result struct {
			Choices []struct {
				Message *searchMessage `json:"message"`
				Finish  string         `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(t.body.Bytes(), &result); err != nil || len(result.Choices) != 1 || result.Choices[0].Message == nil {
			t.invalid = true
		} else {
			choice := result.Choices[0]
			t.message = *choice.Message
			t.finish = choice.Finish
		}
	}
	hasCalls := len(t.message.Calls) > 0
	if t.invalid || (t.finish == "tool_calls") != hasCalls || (hasCalls && t.message.Role != "assistant") {
		forwarder.HTTPError(t.client, r, http.StatusBadGateway, "invalid web search completion")
		return searchMessage{}, false
	}
	if !hasCalls {
		if !t.started {
			_ = forwarder.SendResponse(t.client, &forwarder.UnaryResponse{StatusCode: t.status, Header: t.header, Body: t.body.Bytes()})
		}
		return searchMessage{}, false
	}
	return t.message, true
}
