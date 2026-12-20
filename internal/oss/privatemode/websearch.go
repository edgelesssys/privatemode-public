// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

package privatemode

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/edgelesssys/continuum/internal/oss/persist"
	"github.com/edgelesssys/continuum/internal/oss/websearch/tool"
)

// Take a snapshot of the client so credential rotation cannot switch identities
// between a streamed tool call and its follow-up.
func (c Client) webSearchChat(ctx context.Context, body []byte, opts RequestOptions) (*forwarder.StreamingResponse, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, constants.OpenAIChatCompletionsEndpoint, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	c.cred.Apply(req.Header)
	opts.Header = opts.Header.Clone()
	complete := func(w http.ResponseWriter, req *http.Request) error {
		body, err := persist.ReadBodyUnlimited(req)
		if err != nil {
			return err
		}
		resp, err := c.chatTurn(ctx, body, opts)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		return forwarder.SendResponse(w, resp)
	}

	// The loop writes like an HTTP handler. A synchronous pipe lets the SDK
	// read the visible response incrementally and backpressures the producer.
	reader, writer := io.Pipe()
	w := &searchWriter{PipeWriter: writer, header: make(http.Header), ready: make(chan struct{})}
	go func() {
		err := tool.Run(w, req, body, c.experimentalWebSearch, complete, c.search)
		if w.status == 0 {
			w.err = err
			close(w.ready)
		}
		_ = writer.CloseWithError(err)
	}()
	<-w.ready
	if w.err != nil {
		cancel()
		reader.Close()
		return nil, w.err
	}
	if w.status != http.StatusOK {
		defer cancel()
		defer reader.Close()
		respErr, err := newResponseError(&http.Response{StatusCode: w.status, Header: w.sent, Body: reader})
		if err != nil {
			return nil, err
		}
		return nil, respErr
	}
	return &forwarder.StreamingResponse{StatusCode: w.status, Header: w.sent, Body: &searchBody{reader, cancel}}, nil
}

func (c *Client) search(w http.ResponseWriter, req *http.Request) error {
	if req.Header.Get("Authorization") == "" {
		return fmt.Errorf("web search requires an API key")
	}
	u, err := url.Parse(c.apiBaseURL + req.URL.Path)
	if err != nil {
		return err
	}
	req.URL = u
	req.Header.Set(constants.PrivatemodeClientHeader, constants.PrivatemodeClientSDK)
	resp, err := c.sendAPIRequest(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return forwarder.SendResponse(w, forwarder.NewStreamingResponseWithHeaders(resp))
}

type searchBody struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (b *searchBody) Close() error {
	b.cancel()
	return b.PipeReader.Close()
}

type searchWriter struct {
	*io.PipeWriter
	header http.Header
	ready  chan struct{}
	status int
	sent   http.Header
	err    error
}

func (w *searchWriter) Header() http.Header { return w.header }
func (w *searchWriter) Flush()              {}

func (w *searchWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
		w.sent = w.header.Clone()
		close(w.ready)
	} else if status != http.StatusOK {
		_ = w.CloseWithError(fmt.Errorf("web search failed during streaming: status %d", status))
	}
}
