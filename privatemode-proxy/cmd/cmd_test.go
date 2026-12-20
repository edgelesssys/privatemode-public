// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

package cmd

import (
	"bytes"
	"path/filepath"
	"testing"
	"unicode"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFlagHelp(t *testing.T) {
	cmd := New()
	cmd.Flags().VisitAll(func(flag *pflag.Flag) {
		if flag.Deprecated != "" {
			assert.True(t, flag.Hidden, flag.Name)
		}
		for _, r := range flag.Name {
			assert.False(t, unicode.IsUpper(r), flag.Name)
		}
	})
	for _, name := range []string{"insecure-api-connection", "cdn-base-url", "defer-attestation", "experimental-web-search"} {
		assert.True(t, cmd.Flags().Lookup(name).Hidden, name)
	}
	assert.False(t, experimentalWebSearch)
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetArgs([]string{"--help"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, output.String(), "--api-key string")
	assert.NotContains(t, output.String(), "deprecated")
}

func TestAPIKeyFile(t *testing.T) {
	for _, name := range []string{"api-key"} {
		t.Run(name, func(t *testing.T) {
			cmd := New()
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			// Stop before network setup, proving runProxy recognizes either spelling
			// as an explicitly supplied API key and tries to read the file.
			cmd.SetArgs([]string{"--" + name + "=@" + filepath.Join(t.TempDir(), "missing")})
			require.ErrorContains(t, cmd.Execute(), "failed to read API key file")
			assert.NotContains(t, output.String(), "No API key provided")
		})
	}
}

func TestAPIKeyRequired(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"missing", nil, `required flag(s) "api-key" not set`},
		{"empty", []string{"--api-key="}, "API key must not be empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := New()
			cmd.SetArgs(tc.args)
			require.ErrorContains(t, cmd.Execute(), tc.want)
		})
	}
}
