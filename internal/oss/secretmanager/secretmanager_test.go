// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

package secretmanager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/edgelesssys/continuum/internal/oss/auth"
	"github.com/edgelesssys/continuum/internal/oss/httpapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetSecretUpdatesAfterLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		mock := &updateCounter{}
		sut := New(mock.UpdateFn, auth.APIKey("apikey"))
		ctx := t.Context()

		secret, err := sut.LatestSecret(ctx)
		require.NoError(err)
		assert.Equal(1, mock.calls())

		time.Sleep(1 * time.Minute)
		secret2, err := sut.LatestSecret(ctx)
		// assert no update
		require.NoError(err)
		assert.Equal(1, mock.calls())
		assert.Equal(secret, secret2)

		time.Sleep(secretLifetime)
		secret3, err := sut.LatestSecret(ctx)
		// assert update
		require.NoError(err)
		assert.Equal(2, mock.calls())
		assert.NotEqual(secret, secret3)

		time.Sleep(secretLifetime - secretRefreshBuffer)
		secret4, err := sut.LatestSecret(ctx)
		// assert update
		require.NoError(err)
		assert.Equal(3, mock.calls())
		assert.NotEqual(secret3, secret4)
	})
}

func TestRun(t *testing.T) {
	t.Run("waits for the first successful exchange and refreshes before expiration", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			mock := &updateCounter{}
			sut := New(mock.UpdateFn, auth.APIKey("apikey"))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go sut.Run(ctx, slog.New(slog.DiscardHandler))

			synctest.Wait()
			require.Zero(t, mock.calls())

			updateErr := errors.New("initial exchange failed")
			mock.setError(updateErr)
			_, err := sut.LatestSecret(ctx)
			require.ErrorIs(t, err, updateErr)
			time.Sleep(time.Minute)
			synctest.Wait()
			require.Equal(t, 1, mock.calls())

			mock.setError(nil)
			_, err = sut.LatestSecret(ctx)
			require.NoError(t, err)
			synctest.Wait()
			require.Equal(t, 2, mock.calls())
			require.Equal(t, auth.APIKey("apikey"), mock.lastCredential())

			time.Sleep(45*time.Minute - time.Nanosecond)
			synctest.Wait()
			require.Equal(t, 2, mock.calls())

			time.Sleep(time.Nanosecond)
			synctest.Wait()
			require.Equal(t, 3, mock.calls())
			require.Equal(t, auth.APIKey("apikey"), mock.lastCredential())
		})
	})

	t.Run("backs off on errors and resets after success", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			updateErr := errors.New("update failed")
			mock := &updateCounter{}
			sut := New(mock.UpdateFn, auth.APIKey("apikey"))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, err := sut.LatestSecret(ctx)
			require.NoError(t, err)
			go sut.Run(ctx, slog.New(slog.DiscardHandler))
			synctest.Wait()
			require.Equal(t, 1, mock.calls())

			for i, step := range []struct {
				wait time.Duration
				err  error
			}{
				{45 * time.Minute, updateErr},
				{5 * time.Second, updateErr},
				{10 * time.Second, updateErr},
				{20 * time.Second, updateErr},
				{40 * time.Second, updateErr},
				{60 * time.Second, updateErr},
				{60 * time.Second, nil},
				{45 * time.Minute, updateErr},
				{5 * time.Second, nil},
			} {
				mock.setError(step.err)
				time.Sleep(step.wait - time.Nanosecond)
				synctest.Wait()
				require.Equal(t, i+1, mock.calls(), "update before wait %s elapsed", step.wait)

				time.Sleep(time.Nanosecond)
				synctest.Wait()
				require.Equal(t, i+2, mock.calls(), "update after wait %s elapsed", step.wait)
			}
		})
	})

	for _, state := range []string{"waiting for initial secret", "waiting for refresh", "backing off", "updating"} {
		t.Run("cancellation while "+state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first := true
				sut := New(func(ctx context.Context, _ auth.Credential) (Secret, error) {
					if first {
						first = false
						return Secret{ID: "secret", Data: []byte("data")}, nil
					}
					switch state {
					case "backing off":
						return Secret{}, errors.New("update failed")
					case "updating":
						<-ctx.Done()
						return Secret{}, ctx.Err()
					default:
						return Secret{ID: "secret", Data: []byte("data")}, nil
					}
				}, auth.APIKey("apikey"))
				if state != "waiting for initial secret" {
					_, err := sut.LatestSecret(t.Context())
					require.NoError(t, err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan struct{})
				go func() {
					sut.Run(ctx, slog.New(slog.DiscardHandler))
					close(done)
				}()
				synctest.Wait()
				if state == "backing off" || state == "updating" {
					time.Sleep(40 * time.Minute)
					synctest.Wait()
				}
				select {
				case <-done:
					t.Fatal("Run returned before cancellation")
				default:
				}

				cancel()
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Fatal("Run did not return after cancellation")
				}
			})
		})
	}
}

func TestBackgroundRefreshKeepsValidSecretAvailable(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("refresh fails=%t", fail), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				calls := 0
				sut := New(func(context.Context, auth.Credential) (Secret, error) {
					calls++
					if calls == 1 {
						return Secret{ID: "initial", Data: []byte("initial data")}, nil
					}
					if calls == 2 {
						<-release
						if fail {
							return Secret{}, errors.New("refresh failed")
						}
					}
					return Secret{ID: "refreshed", Data: []byte("refreshed data")}, nil
				}, auth.APIKey("key"))
				initial, err := sut.LatestSecret(t.Context())
				require.NoError(t, err)
				require.WithinDuration(t, time.Now().Add(50*time.Minute), initial.ExpirationDate, 0)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go sut.Run(ctx, slog.New(slog.DiscardHandler))
				time.Sleep(45 * time.Minute)
				synctest.Wait()

				read := make(chan Secret, 1)
				go func() {
					// Reapplying the same credential must not invalidate the in-flight refresh.
					sut.SetCredential(auth.APIKey("key"))
					secret, err := sut.LatestSecret(t.Context())
					assert.NoError(t, err)
					read <- secret
				}()
				synctest.Wait()
				select {
				case secret := <-read:
					require.Equal(t, initial, secret)
				default:
					t.Fatal("valid secret read blocked on background refresh")
				}

				unblock()
				synctest.Wait()
				if fail {
					secret, err := sut.LatestSecret(t.Context())
					require.NoError(t, err)
					require.Equal(t, initial, secret)
					time.Sleep(5 * time.Second)
					synctest.Wait()
				}
				secret, err := sut.LatestSecret(t.Context())
				require.NoError(t, err)
				require.Equal(t, "refreshed", secret.ID)
				require.Equal(t, []byte("refreshed data"), secret.Data)
			})
		})
	}
}

func TestExpiredSecretWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		calls := 0
		sut := New(func(context.Context, auth.Credential) (Secret, error) {
			calls++
			if calls == 1 {
				return Secret{ID: "initial"}, nil
			}
			<-release
			return Secret{ID: "replacement", Data: []byte("new data")}, nil
		}, auth.APIKey("key"))
		_, err := sut.LatestSecret(t.Context())
		require.NoError(t, err)
		time.Sleep(50 * time.Minute)
		results := make(chan Secret, 5)
		for range cap(results) {
			go func() {
				secret, err := sut.LatestSecret(t.Context())
				assert.NoError(t, err)
				results <- secret
			}()
		}
		synctest.Wait()
		require.Empty(t, results, "expired secrets must not be returned")

		for _, wait := range []func(context.Context) error{
			func(ctx context.Context) error {
				_, err := sut.LatestSecret(ctx)
				return err
			},
			sut.ForceUpdate,
		} {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- wait(ctx) }()
			synctest.Wait()
			cancel()
			synctest.Wait()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			default:
				t.Fatal("cancelled waiter did not return")
			}
		}

		unblock()
		synctest.Wait()
		require.Len(t, results, cap(results))
		for range cap(results) {
			secret := <-results
			require.Equal(t, "replacement", secret.ID)
			require.Equal(t, []byte("new data"), secret.Data)
		}
		require.Equal(t, 2, calls, "concurrent readers must share a refresh")
		require.NoError(t, sut.ForceUpdate(t.Context()))
		require.Equal(t, 3, calls, "forced updates must not reuse the cached secret")
	})
}

func TestUnauthorizedRefresh(t *testing.T) {
	unauthorized := false
	sut := New(func(context.Context, auth.Credential) (Secret, error) {
		if unauthorized {
			return Secret{}, httpapi.ErrUnauthorized
		}
		return Secret{ID: "initial"}, nil
	}, auth.APIKey("key"))
	_, err := sut.LatestSecret(t.Context())
	require.NoError(t, err)

	unauthorized = true
	require.ErrorIs(t, sut.ForceUpdate(t.Context()), httpapi.ErrUnauthorized)
	secret, err := sut.LatestSecret(t.Context())
	require.NoError(t, err)
	require.Equal(t, "initial", secret.ID)
}

func TestSetCredential(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		mock := &updateCounter{}
		sut := New(mock.UpdateFn, auth.Credential{})
		ctx := t.Context()

		// Without a credential, no secret can be obtained.
		_, err := sut.LatestSecret(ctx)
		require.Error(err)

		// SetCredential makes a credential available without triggering an update itself.
		sut.SetCredential(auth.APIKey("first"))
		assert.Equal(0, mock.calls())

		// The next secret update uses the credential that was set.
		_, err = sut.LatestSecret(ctx)
		require.NoError(err)
		assert.Equal(1, mock.calls())
		assert.Equal(auth.APIKey("first"), mock.lastCredential())

		// Replacing the credential affects the next secret update.
		sut.SetCredential(auth.APIKey("second"))
		require.NoError(sut.ForceUpdate(ctx))
		assert.Equal(2, mock.calls())
		assert.Equal(auth.APIKey("second"), mock.lastCredential())
	})
}

type updateCounter struct {
	mu       sync.Mutex
	isCalled int
	lastCred auth.Credential
	err      error
}

func (f *updateCounter) UpdateFn(_ context.Context, cred auth.Credential) (Secret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.isCalled++
	f.lastCred = cred
	return Secret{}, f.err
}

func (f *updateCounter) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.isCalled
}

func (f *updateCounter) lastCredential() auth.Credential {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastCred
}

func (f *updateCounter) setError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}
