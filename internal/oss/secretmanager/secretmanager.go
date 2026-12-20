// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

// Package secretmanager manages the lifetime of a secret and always returns an up-to-date secret.
package secretmanager

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/edgelesssys/continuum/internal/oss/auth"
	"k8s.io/utils/clock"
)

const (
	secretLifetime      = time.Hour
	secretRefreshBuffer = 10 * time.Minute
	secretRefreshAhead  = 5 * time.Minute
)

// SecretManager manages the lifetime of a secret and always returns an up-to-date secret.
type SecretManager struct {
	secret         *Secret
	updateSecretFn updateSecretFn
	mut            sync.Mutex
	updating       chan struct{} // closed when the in-flight update finishes
	clock          clock.Clock
	credential     auth.Credential
	secretReady    chan struct{} // closed after the first successful exchange
}

// Secret includes all the information needed to identify and use a secret.
type Secret struct {
	ID             string
	Data           []byte
	ManifestDigest string // Hex-encoded SHA-256 of the attested manifest, when recorded.
	ExpirationDate time.Time
}

// Map returns the secret as a map.
func (s Secret) Map() map[string][]byte {
	return map[string][]byte{
		s.ID: s.Data,
	}
}

type updateSecretFn func(ctx context.Context, cred auth.Credential) (Secret, error)

// New creates a new SecretManager.
// To do eager attestation, call LatestSecret afterward and discard the secret.
func New(updateSecretFn updateSecretFn, cred auth.Credential) *SecretManager {
	return &SecretManager{
		updateSecretFn: updateSecretFn,
		clock:          clock.RealClock{},
		credential:     cred,
		secretReady:    make(chan struct{}),
	}
}

// LatestSecret returns the current secret. If the secret is older than the lifetime, a new secret is generated.
func (sm *SecretManager) LatestSecret(ctx context.Context) (Secret, error) {
	return sm.latestSecret(ctx, 0)
}

// latestSecret refreshes when the secret is within refreshAhead of expiration.
func (sm *SecretManager) latestSecret(ctx context.Context, refreshAhead time.Duration) (Secret, error) {
	sm.mut.Lock()
	defer sm.mut.Unlock()

	for {
		if sm.credential.IsZero() {
			return Secret{}, errors.New("don't have a credential yet")
		}
		if sm.secret != nil && sm.clock.Now().Before(sm.secret.ExpirationDate.Add(-refreshAhead)) {
			return *sm.secret, nil
		}
		if sm.updating == nil {
			break
		}
		if err := sm.waitForUpdate(ctx); err != nil {
			return Secret{}, err
		}
	}
	if err := sm.updateSecret(ctx); err != nil {
		return Secret{}, err
	}
	return *sm.secret, nil
}

// ForceUpdate forces an immediate secret update, regardless of expiration status.
func (sm *SecretManager) ForceUpdate(ctx context.Context) error {
	sm.mut.Lock()
	defer sm.mut.Unlock()

	for sm.updating != nil {
		if err := sm.waitForUpdate(ctx); err != nil {
			return err
		}
	}
	return sm.updateSecret(ctx)
}

// SetCredential replaces the credential used for subsequent secret updates.
func (sm *SecretManager) SetCredential(cred auth.Credential) {
	sm.mut.Lock()
	defer sm.mut.Unlock()

	sm.credential = cred
}

// Run waits for the first successful exchange, then keeps the secret up-to-date.
func (sm *SecretManager) Run(ctx context.Context, log *slog.Logger) {
	select {
	case <-ctx.Done():
		log.InfoContext(ctx, "Context cancelled, stopping...")
		return
	case <-sm.secretReady:
	}

	const initialBackoff = 5 * time.Second
	const maxBackoff = 60 * time.Second
	backoff := initialBackoff
	for {
		var wait time.Duration
		secret, err := sm.latestSecret(ctx, secretRefreshAhead)
		if err != nil {
			if ctx.Err() != nil {
				log.InfoContext(ctx, "Context cancelled, stopping...")
				return
			}
			log.ErrorContext(ctx, "Failed to update secret", "error", err, "backoff", backoff)
			wait = backoff
			backoff = min(backoff*2, maxBackoff)
		} else {
			log.InfoContext(ctx, "Secret updated successfully")
			backoff = initialBackoff
			wait = secret.ExpirationDate.Add(-secretRefreshAhead).Sub(sm.clock.Now())
		}

		select {
		case <-ctx.Done():
			log.InfoContext(ctx, "Context cancelled, stopping...")
			return
		case <-sm.clock.After(wait):
		}
	}
}

// waitForUpdate waits without holding sm.mut and allows each waiter to cancel independently.
// The caller must hold sm.mut. It is held again on return.
func (sm *SecretManager) waitForUpdate(ctx context.Context) error {
	done := sm.updating
	sm.mut.Unlock()
	defer sm.mut.Lock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return ctx.Err()
	}
}

// updateSecret runs network work outside sm.mut. The caller must hold sm.mut
// and ensure no update is in flight. The lock is held again on return.
func (sm *SecretManager) updateSecret(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	now := sm.clock.Now()
	cred := sm.credential
	sm.updating = make(chan struct{})
	sm.mut.Unlock()
	secret, err := sm.updateSecretFn(ctx, cred)
	sm.mut.Lock()
	close(sm.updating)
	sm.updating = nil

	if err != nil {
		return err
	}
	firstSecret := sm.secret == nil
	// Clock.Now() returns the current time with monotonic time. Some operations on monotonic
	// times do not work on MacOS as the OS stops the monotonic clock when the system goes
	// to sleep. This leads to expiration time comparison failure after sleep.
	// To prevent this, we must remove the monotonic part using Round(0).
	// Cf. https://pkg.go.dev/time#hdr-Monotonic_Clocks
	secret.ExpirationDate = now.Round(0).Add(secretLifetime - secretRefreshBuffer)
	sm.secret = &secret
	if firstSecret {
		close(sm.secretReady)
	}
	return nil
}
