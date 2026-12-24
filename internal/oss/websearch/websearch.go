// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

// Package websearch defines the private search protocol used by Privatemode clients.
package websearch

import (
	"errors"
	"strconv"

	"github.com/tidwall/gjson"
)

// Endpoint accepts a POST with a SearchRequest at the gateway.
const Endpoint = "/privatemode/v1/web-search"

// MaxRequestBytes limits the JSON search request at the gateway and relay.
const MaxRequestBytes = 64 << 10

// ParseOptions returns the per-search result limit for a chat or relay request.
// Exa's Auto price includes up to ten results.
func ParseOptions(options gjson.Result) (int, error) {
	if mode := options.Get("mode"); mode.Exists() && mode.Str != "auto" {
		return 0, errors.New("mode must be auto")
	}
	limit := options.Get("max_results")
	if !limit.Exists() {
		return 5, nil
	}
	maxResults, err := strconv.Atoi(limit.Raw)
	if err != nil || maxResults < 1 || maxResults > 10 {
		return 0, errors.New("max_results must be an integer from 1 to 10")
	}
	return maxResults, nil
}

// SearchRequest pairs the model's query with the caller's result limit.
type SearchRequest struct {
	Query      string `json:"query"`
	MaxResults int    `json:"max_results,omitempty"`
}

// SearchResponse holds the results of a search, most relevant first.
type SearchResponse struct {
	Results []Result `json:"results"`
}

// Result is a web page found by a search.
type Result struct {
	Title         string `json:"title"`
	URL           string `json:"url"`
	PublishedDate string `json:"published_date,omitempty"`
	Text          string `json:"text"`
}
