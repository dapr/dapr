/*
Copyright 2021 The Dapr Authors
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package resiliency

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"
	"google.golang.org/grpc/codes"

	"github.com/dapr/dapr/pkg/resiliency/breaker"
	"github.com/dapr/kit/logger"
	"github.com/dapr/kit/retry"
)

type (
	// Operation represents a function to invoke with resiliency policies applied.
	Operation[T any] func(ctx context.Context) (T, error)

	// Runner represents a function to invoke `oper` with resiliency policies applied.
	Runner[T any] func(oper Operation[T]) (T, error)

	// ComponentContextFn decorates a context immediately before a component
	// operation runs. Dapr uses it to attach the workload's SPIFFE identity
	// (the X.509 and JWT SVID sources) to the context, so components can extract
	// a credential to authenticate to their backing infrastructure service.
	ComponentContextFn = func(context.Context) context.Context
)

type doneCh[T any] struct {
	res T
	err error
}

type attemptsCtxKey struct{}

// PolicyDefinition contains a definition for a policy, used to create a Runner.
type PolicyDefinition struct {
	log  logger.Logger
	name string
	// Names of the timeout and retry policies in the Resiliency spec, for log lines.
	timeoutName               string
	retryName                 string
	t                         time.Duration
	r                         *Retry
	cb                        *breaker.CircuitBreaker
	addTimeoutActivatedMetric func()
	addRetryActivatedMetric   func()
	addCBStateChangedMetric   func()

	// componentCtxFn decorates the operation context for component policies
	// only. It is nil for all other policy kinds (service, actor, built-in).
	componentCtxFn ComponentContextFn
}

// ComponentContext decorates ctx for this policy. For component policies (those
// created by Resiliency.ComponentOutboundPolicy and ComponentInboundPolicy) it
// attaches the workload's SPIFFE identity so the component can authenticate to
// its backing infrastructure; it is a no-op for every other policy. The Runner
// applies this automatically, so call it directly only for component operations
// that bypass the Runner (e.g. long-lived Subscribe/Read calls).
func (p PolicyDefinition) ComponentContext(ctx context.Context) context.Context {
	if p.componentCtxFn == nil {
		return ctx
	}
	return p.componentCtxFn(ctx)
}

// NewPolicyDefinition returns a PolicyDefinition object with the given parameters.
func NewPolicyDefinition(log logger.Logger, name string, t time.Duration, r *Retry, cb *breaker.CircuitBreaker) *PolicyDefinition {
	return &PolicyDefinition{
		log:  log,
		name: name,
		t:    t,
		r:    r,
		cb:   cb,
	}
}

// policyName returns the configured policy name, falling back to the policy
// definition's name for policies built without one.
func (p PolicyDefinition) policyName(name string) string {
	if name != "" {
		return name
	}
	return p.name
}

// logTimeout logs a timeout at warning level the first time it fires for an
// operation, and at debug level after that, to keep log volume down.
func (p PolicyDefinition) logTimeout(ctx context.Context, first bool) {
	logf := p.log.Debugf
	if first {
		logf = p.log.Warnf
	}
	// Without a retry policy there is no attempt number in the context.
	attempt := max(GetAttempt(ctx), 1)
	logf("Resiliency timeout (%s): operation %s timed out after %v (attempt %d)", p.policyName(p.timeoutName), p.name, p.t, attempt)
}

// String implements fmt.Stringer and is used for debugging.
func (p PolicyDefinition) String() string {
	return fmt.Sprintf(
		"Policy: name='%s' timeout='%v' retry=(%v) circuitBreaker=(%v)",
		p.name, p.t, p.r, p.cb,
	)
}

// HasRetries returns true if the policy is configured to have more than 1 retry.
func (p PolicyDefinition) HasRetries() bool {
	return p.r != nil && p.r.MaxRetries != 0
}

// Timeout returns the policy's timeout, or 0 if none is configured.
func (p PolicyDefinition) Timeout() time.Duration {
	return p.t
}

// HasBoundedRetries reports whether a retry policy is configured and can run
// out of attempts on its own. A nil retry means no policy was configured for
// this operation at all.
//
// A non-negative MaxRetries bounds the attempt count; 0 counts, because it is
// an explicit "try once, then give up". An exponential policy is also bounded
// by MaxElapsedTime, which backoff enforces independently of the attempt
// count, so it exhausts even when MaxRetries is negative.
func (p PolicyDefinition) HasBoundedRetries() bool {
	if p.r == nil {
		return false
	}
	if p.r.MaxRetries >= 0 {
		return true
	}
	return p.r.Policy == retry.PolicyExponential && p.r.MaxElapsedTime > 0
}

// RetryExcluded reports whether err is one the policy's retry condition
// excludes, which stops the retry loop after a single attempt. That is a
// decision not to retry this particular failure, not a budget that ran out.
func (p PolicyDefinition) RetryExcluded(err error) bool {
	if p.r == nil {
		return false
	}
	var cErr CodeError
	if !errors.As(err, &cErr) {
		return false
	}
	return !p.r.ErrorNeedRetry(cErr)
}

type RunnerOpts[T any] struct {
	// The disposer is a function which is invoked when the operation fails, including due to timing out in a background goroutine. It receives the value returned by the operation function as long as it's non-zero (e.g. non-nil for pointer types).
	// The disposer can be used to perform cleanup tasks on values returned by the operation function that would otherwise leak (because they're not returned by the result of the runner).
	Disposer func(T)

	// The accumulator is a function that is invoked synchronously when an operation completes without timing out, whether successfully or not. It receives the value returned by the operation function as long as it's non-zero (e.g. non-nil for pointer types).
	// The accumulator can be used to collect intermediate results and not just the final ones, for example in case of working with batched operations.
	Accumulator func(T)
}

// Windows nanotime advances once per timer tick, so a downstream can enforce
// the propagated deadline before time.Now() reads past it.
const deadlineClockTolerance = 16 * time.Millisecond

// timeoutError returns the timeout to report for an attempt which returned
// err after its deadline passed, and nil when the attempt did not time out.
// The operation can observe the deadline before the runner does and fail with
// its own error, such as a gRPC status derived from the cancelled context, or
// a DeadlineExceeded or Canceled answered by a downstream enforcing the
// propagated deadline in the gap before the local timer cancels ctx. A gRPC
// server whose deadline fires resets the stream with CANCEL, which the client
// reads as Canceled. Reporting the timeout instead keeps a retry condition
// matching on status codes from reading that as the operation's answer and
// refusing the retry.
func timeoutError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil
	}
	if !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	if time.Until(deadline) <= deadlineClockTolerance {
		var cErr CodeError
		if errors.As(err, &cErr) &&
			(cErr.StatusCode == int32(codes.DeadlineExceeded) || cErr.StatusCode == int32(codes.Canceled)) {
			return context.DeadlineExceeded
		}
	}
	return nil
}

// NewRunner returns a policy runner that encapsulates the configured resiliency policies in a simple execution wrapper.
// We can't implement this as a method of the Resiliency struct because we can't yet use generic methods in structs.
func NewRunner[T any](ctx context.Context, def *PolicyDefinition) Runner[T] {
	return NewRunnerWithOptions(ctx, def, RunnerOpts[T]{})
}

// NewRunnerWithOptions is like NewRunner but allows setting additional options
func NewRunnerWithOptions[T any](ctx context.Context, def *PolicyDefinition, opts RunnerOpts[T]) Runner[T] {
	if def == nil {
		return func(oper Operation[T]) (T, error) {
			rRes, rErr := oper(ctx)
			if opts.Accumulator != nil && !isZero(rRes) {
				opts.Accumulator(rRes)
			}
			return rRes, rErr
		}
	}

	// For component policies this attaches the workload's SPIFFE identity to the
	// context that every attempt (and the operation itself) derives from. It is
	// a no-op for non-component policies.
	ctx = def.ComponentContext(ctx)

	var zero T
	timeoutMetricsActivated := atomic.Bool{}
	return func(oper Operation[T]) (T, error) {
		timeoutLogged := atomic.Bool{}
		operation := oper
		if def.t > 0 {
			// Handle timeout
			operCopy := operation
			operation = func(ctx context.Context) (T, error) {
				callerCtx := ctx
				ctx, cancel := context.WithTimeout(ctx, def.t)
				defer cancel()

				// The attempt also ends when the caller cancels or its own, earlier
				// deadline passes. The policy did not fire then, so don't log it.
				deadline, _ := ctx.Deadline()
				callerDeadline, ok := callerCtx.Deadline()
				callerFirst := ok && !deadline.Before(callerDeadline)
				logTimeout := func() {
					// Once the policy timeout fired, a later cancel by the caller doesn't matter.
					policyFired := errors.Is(ctx.Err(), context.DeadlineExceeded)
					if callerFirst || (!policyFired && callerCtx.Err() != nil) {
						return
					}
					def.logTimeout(ctx, timeoutLogged.CompareAndSwap(false, true))
				}

				done := make(chan doneCh[T], 1)
				go func() {
					rRes, rErr := operCopy(ctx)

					// If the channel is full, it means we had a timeout
					select {
					case done <- doneCh[T]{rRes, rErr}:
						// No timeout, all good
					default:
						// The operation has timed out
						// Invoke the disposer if we have a non-zero return value
						// Note that in case of timeouts we do not invoke the accumulator
						if opts.Disposer != nil && !isZero(rRes) {
							opts.Disposer(rRes)
						}
					}
				}()

				select {
				case v := <-done:
					if terr := timeoutError(ctx, v.err); terr != nil {
						logTimeout()
						if opts.Disposer != nil && !isZero(v.res) {
							opts.Disposer(v.res)
						}
						if def.addTimeoutActivatedMetric != nil && timeoutMetricsActivated.CompareAndSwap(false, true) {
							def.addTimeoutActivatedMetric()
						}
						return zero, terr
					}
					return v.res, v.err
				case <-ctx.Done():
					logTimeout()
					// Because done has a capacity of 1, adding a message on the channel signals that there was a timeout
					// However, the response may have arrived in the meanwhile, so we need to also check if something was added
					select {
					case done <- doneCh[T]{}:
						// All good, nothing to do here
					default:
						// The response arrived at the same time as the context deadline, and the channel has a message
						v := <-done

						// Invoke the disposer if the return value is non-zero
						// Note that in case of timeouts we do not invoke the accumulator
						if opts.Disposer != nil && !isZero(v.res) {
							opts.Disposer(v.res)
						}
					}
					if def.addTimeoutActivatedMetric != nil && timeoutMetricsActivated.CompareAndSwap(false, true) {
						def.addTimeoutActivatedMetric()
					}
					return zero, ctx.Err()
				}
			}
		}

		if opts.Accumulator != nil {
			operCopy := operation
			operation = func(ctx context.Context) (T, error) {
				rRes, rErr := operCopy(ctx)
				if !isZero(rRes) {
					opts.Accumulator(rRes)
				}
				return rRes, rErr
			}
		}

		if def.cb != nil {
			operCopy := operation
			operation = func(ctx context.Context) (T, error) {
				prevState := def.cb.State()
				resAny, err := def.cb.Execute(func() (any, error) {
					return operCopy(ctx)
				})
				if def.addCBStateChangedMetric != nil && prevState != def.cb.State() {
					def.addCBStateChangedMetric()
				}
				if def.r != nil && breaker.IsErrorPermanent(err) {
					// Break out of retry
					err = backoff.Permanent(err)
				}
				res, ok := resAny.(T)
				if !ok && resAny != nil {
					err = errors.New("cannot cast response to specific type")
					if def.r != nil {
						// Break out of retry
						err = backoff.Permanent(err)
					}
				}
				return res, err
			}
		}

		if def.r == nil {
			return operation(ctx)
		}

		// Use retry/back off
		b := def.r.NewBackOffWithContext(ctx)
		attempts := atomic.Int32{}
		retried := atomic.Bool{}
		retryName := def.policyName(def.retryName)
		res, err := backoff.RetryNotifyWithData(
			func() (T, error) {
				attempt := attempts.Add(1)
				opCtx := context.WithValue(ctx, attemptsCtxKey{}, attempt)
				rRes, rErr := operation(opCtx)
				// In case of an error, if we have a disposer we invoke it with the return value, then reset the return value
				if rErr != nil && opts.Disposer != nil && !isZero(rRes) {
					opts.Disposer(rRes)
					rRes = zero
				}
				var cErr CodeError
				if errors.As(rErr, &cErr) {
					if def.r.statusCodeNeedRetry(cErr.StatusCode) {
						return rRes, rErr
					} else {
						return rRes, backoff.Permanent(rErr)
					}
				}
				return rRes, rErr
			},
			b,
			// Called before every retry. The first retry of an operation is logged
			// at warning level and the rest at debug level, to keep log volume down.
			func(opErr error, d time.Duration) {
				logf := def.log.Debugf
				if retried.CompareAndSwap(false, true) {
					logf = def.log.Warnf
					// The activation metric counts operations that needed a retry, not retries.
					if def.addRetryActivatedMetric != nil {
						def.addRetryActivatedMetric()
					}
				}
				logf("Resiliency retry (%s): error processing operation %s (attempt %d). Retrying in %v…", retryName, def.name, attempts.Load(), d)
				def.log.Debugf("Error for operation %s was: %v", def.name, opErr)
			},
		)
		if err == nil && retried.Load() {
			def.log.Infof("Resiliency retry (%s): recovered processing operation %s after %d attempts", retryName, def.name, attempts.Load())
		}
		return res, err
	}
}

// DisposerCloser is a Disposer function for RunnerOpts that invokes Close() on the object.
func DisposerCloser[T io.Closer](obj T) {
	_ = obj.Close()
}

// GetAttempt returns the attempt number from a context
// Attempts are numbered from 1 onwards.
// If the context doesn't have an attempt number, returns 0
func GetAttempt(ctx context.Context) int32 {
	v := ctx.Value(attemptsCtxKey{})
	attempt, ok := v.(int32)
	if !ok {
		return 0
	}
	return attempt
}

func isZero(val any) bool {
	return reflect.ValueOf(val).IsZero()
}
