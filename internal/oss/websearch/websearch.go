// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

// Package websearch defines the private search protocol used by Privatemode clients.
package websearch

// Endpoint accepts a POST with a SearchRequest at the gateway.
const Endpoint = "/privatemode/v1/web-search"

// MaxRequestBytes limits the JSON search request at the gateway and relay.
const MaxRequestBytes = 64 << 10

// SearchRequest is a search query the model asked for.
type SearchRequest struct {
	Query string `json:"query"`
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
