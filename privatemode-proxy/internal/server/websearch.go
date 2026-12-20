// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

package server

import (
	"net/http"

	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/edgelesssys/continuum/internal/oss/websearch/tool"
)

func (s *Server) webSearchChat(w http.ResponseWriter, r *http.Request, body []byte) {
	client := &searchClient{ResponseWriter: w}
	complete := func(w http.ResponseWriter, r *http.Request) error {
		s.forwardChat(w, r)
		return nil
	}
	search := func(w http.ResponseWriter, r *http.Request) error {
		s.forwardUnencrypted(w, r)
		return nil
	}
	if err := tool.Run(client, r, body, s.experimentalWebSearch, complete, search); err != nil {
		forwarder.HTTPError(client, r, http.StatusInternalServerError, "running web search")
	}
}

// A model can emit a text preamble before deciding to call a tool. Once the
// client has received text, subsequent turns share the open SSE response.
type searchClient struct {
	http.ResponseWriter
	started bool
}

func (c *searchClient) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *searchClient) WriteHeader(status int) {
	if !c.started {
		c.ResponseWriter.WriteHeader(status)
		c.started = true
	} else if status != http.StatusOK {
		// An HTTP error body would corrupt the stream after headers were sent.
		panic(http.ErrAbortHandler)
	}
}
