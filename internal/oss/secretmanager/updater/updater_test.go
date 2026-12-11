// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

package updater

import (
	"context"
	"crypto/x509"
	"testing"
	"testing/synctest"
	"time"

	"github.com/avast/retry-go/v5"
	"github.com/edgelesssys/continuum/internal/oss/auth"
	"github.com/edgelesssys/continuum/internal/oss/logging"
	"github.com/stretchr/testify/assert"
)

func TestUpdateSecret(t *testing.T) {
	testCases := map[string]struct {
		wantErr   bool
		customize func(*Updater)
	}{
		"succeeds after client TLS config is updated": {},
		"fails when TLS config update fails": {
			customize: func(sut *Updater) {
				sut.caGetter = &stubCAGetter{
					err: assert.AnError,
				}
			},
			wantErr: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			log := logging.NewLogger(logging.DefaultFlagValue)
			secretClient := &stubSecretClient{
				errWithoutCA: assert.AnError,
			}
			sut := &Updater{
				ssClient:  secretClient,
				caGetter:  &stubCAGetter{},
				log:       log,
				retryOpts: []retry.Option{retry.Delay(time.Millisecond), retry.Attempts(2)},
			}
			if tc.customize != nil {
				tc.customize(sut)
			}

			id, data, err := sut.UpdateSecret(t.Context(), auth.APIKey(""))
			assert := assert.New(t)
			if tc.wantErr {
				assert.Error(err)
				return
			}
			assert.NoError(err)
			assert.Equal("id", id)
			assert.EqualValues("data", data)
		})
	}
}

func TestUpdateSecretDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		caDelay       time.Duration
		secretDelay   time.Duration
		caErr         error
		callerTimeout time.Duration
		wantDuration  time.Duration
	}{
		"stalled attestation": {caDelay: 2 * time.Minute, wantDuration: time.Minute},
		"stalled exchange":    {secretDelay: 2 * time.Minute, wantDuration: time.Minute},
		"shared deadline":     {caDelay: 40 * time.Second, secretDelay: 40 * time.Second, wantDuration: time.Minute},
		"includes retries":    {caDelay: 25 * time.Second, caErr: assert.AnError, wantDuration: time.Minute},
		"earlier caller deadline": {
			caDelay: 2 * time.Minute, callerTimeout: 5 * time.Second, wantDuration: 5 * time.Second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.callerTimeout != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.callerTimeout)
					defer cancel()
				}
				sut := New(&stubSecretClient{delay: tc.secretDelay}, &stubCAGetter{delay: tc.caDelay, err: tc.caErr}, logging.NewLogger(logging.DefaultFlagValue))
				start := time.Now()
				id, data, err := sut.UpdateSecret(ctx, auth.APIKey("test"))
				assert.ErrorIs(t, err, context.DeadlineExceeded)
				assert.Empty(t, id)
				assert.Nil(t, data)
				assert.Equal(t, tc.wantDuration, time.Since(start))
			})
		})
	}
}

type stubCAGetter struct {
	err   error
	delay time.Duration
}

func (c *stubCAGetter) GetMeshCA(ctx context.Context, _ auth.Credential) (*x509.Certificate, error) {
	if c.delay > 0 {
		select {
		case <-time.After(c.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &x509.Certificate{}, c.err
}

type stubSecretClient struct {
	errWithoutCA error
	delay        time.Duration
}

func (s *stubSecretClient) ExchangeSecret(ctx context.Context, meshCA *x509.Certificate, _ auth.Credential) (string, []byte, error) {
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return "", nil, ctx.Err()
		}
	}
	if meshCA == nil {
		return "", nil, s.errWithoutCA
	}
	return "id", []byte("data"), nil
}
