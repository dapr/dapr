/*
Copyright 2024 The Dapr Authors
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

package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cenkalti/backoff/v4"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/utils/clock"

	workflowacl "github.com/dapr/dapr/pkg/acl/workflow"
	"github.com/dapr/dapr/pkg/actors/api"
	actorerrors "github.com/dapr/dapr/pkg/actors/errors"
	"github.com/dapr/dapr/pkg/actors/internal/placement"
	"github.com/dapr/dapr/pkg/actors/reminders"
	"github.com/dapr/dapr/pkg/actors/table"
	targetserrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/api/grpc/manager"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	diagutils "github.com/dapr/dapr/pkg/diagnostics/utils"
	"github.com/dapr/dapr/pkg/messages"
	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.runtime.actors.router")

// errRouterClosed is the cancellation cause used when the actor runtime shuts
// down with calls still in flight. CallStream maps it to ErrActorRuntimeClosed
// (gRPC Unavailable), so a workflow wait reports that the sidecar went away
// rather than a plain context cancellation that clients treat as final.
var errRouterClosed = errors.New("actor runtime is shutting down")

type Interface interface {
	Run(ctx context.Context) error
	Call(ctx context.Context, req *internalv1pb.InternalInvokeRequest) (*internalv1pb.InternalInvokeResponse, error)
	CallWithoutRetries(ctx context.Context, req *internalv1pb.InternalInvokeRequest) (*internalv1pb.InternalInvokeResponse, error)
	CallReminder(ctx context.Context, reminder *api.Reminder) error
	CallStream(ctx context.Context, req *internalv1pb.InternalInvokeRequest, fn func(*internalv1pb.InternalInvokeResponse) (bool, error)) error
}

type Options struct {
	Namespace          string
	AppID              string
	Table              table.Interface
	Placement          placement.Interface
	Resiliency         resiliency.Provider
	Reminders          reminders.Interface
	GRPC               *manager.Manager
	MaxRequestBodySize int
}

type router struct {
	namespace string
	appID     string

	table      table.Interface
	placement  placement.Interface
	resiliency resiliency.Provider
	reminders  reminders.Interface
	grpc       *manager.Manager

	clock clock.Clock

	callOptions []grpc.CallOption

	lock   sync.RWMutex
	ctxs   sync.Map
	idx    atomic.Uint64
	closed bool
}

func New(opts Options) Interface {
	return &router{
		namespace:  opts.Namespace,
		appID:      opts.AppID,
		table:      opts.Table,
		placement:  opts.Placement,
		resiliency: opts.Resiliency,
		grpc:       opts.GRPC,
		reminders:  opts.Reminders,
		clock:      clock.RealClock{},
		callOptions: []grpc.CallOption{
			grpc.MaxCallRecvMsgSize(opts.MaxRequestBodySize),
			grpc.MaxCallSendMsgSize(opts.MaxRequestBodySize),
		},
		ctxs: sync.Map{},
	}
}

func (r *router) Run(ctx context.Context) error {
	<-ctx.Done()

	r.lock.Lock()
	r.closed = true
	r.lock.Unlock()

	r.ctxs.Range(func(key, value any) bool {
		cancel := value.(context.CancelCauseFunc)
		cancel(errRouterClosed)
		return true
	})

	return ctx.Err()
}

// closedError maps the cancellation of an in-flight stream by a router
// shutdown to ErrActorRuntimeClosed (gRPC Unavailable), so a client blocked on a
// workflow wait retries against the next sidecar instead of seeing a final
// Canceled. Non-cancellation errors and caller-side cancellations keep their
// original error.
func closedError(ctx context.Context, err error) error {
	if err == nil || !errors.Is(context.Cause(ctx), errRouterClosed) {
		return err
	}
	if errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
		return messages.ErrActorRuntimeClosed
	}
	return err
}

func (r *router) Call(ctx context.Context, req *internalv1pb.InternalInvokeRequest) (*internalv1pb.InternalInvokeResponse, error) {
	return r.call(ctx, req, true)
}

// CallWithoutRetries is Call without the built-in actor-not-found retries, as
// CallReminder is with SkipRetries: the call makes one attempt, and returns
// its error, such as a lookup with no address for the actor, to a caller that
// retries on its own terms.
func (r *router) CallWithoutRetries(ctx context.Context, req *internalv1pb.InternalInvokeRequest) (*internalv1pb.InternalInvokeResponse, error) {
	return r.call(ctx, req, false)
}

func (r *router) call(ctx context.Context, req *internalv1pb.InternalInvokeRequest, retries bool) (*internalv1pb.InternalInvokeResponse, error) {
	ctx, cancel := r.withContext(ctx)
	defer cancel()

	var res *internalv1pb.InternalInvokeResponse
	var err error

	if !retries || r.resiliency.PolicyDefined(req.GetActor().GetActorType(), resiliency.ActorPolicy{}) {
		res, err = r.callActor(ctx, req)
	} else {
		res, err = runBuiltInPolicy(ctx, r, func(ctx context.Context) (*internalv1pb.InternalInvokeResponse, error) {
			return r.callActor(ctx, req)
		})
	}

	// Don't bubble perminant errors up to the caller to interfere with top level
	// retries.
	if _, ok := err.(*backoff.PermanentError); ok {
		err = errors.Unwrap(err)
	}

	return res, err
}

func (r *router) CallReminder(ctx context.Context, req *api.Reminder) error {
	ctx, cancel := r.withContext(ctx)
	defer cancel()

	if req.SkipLock || req.SkipRetries {
		return r.callReminder(ctx, req)
	}

	if r.resiliency.PolicyDefined(req.ActorType, resiliency.ActorPolicy{}) {
		return r.callReminder(ctx, req)
	} else {
		_, err := runBuiltInPolicy(ctx, r, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, r.callReminder(ctx, req)
		})
		return err
	}
}

func (r *router) CallStream(ctx context.Context,
	req *internalv1pb.InternalInvokeRequest,
	stream func(*internalv1pb.InternalInvokeResponse) (bool, error),
) error {
	ctx, cancel := r.withContext(ctx)
	defer cancel()

	_, err := runBuiltInPolicy(ctx, r, func(ctx context.Context) (struct{}, error) {
		serr := r.callStream(ctx, req, stream)
		// Suppress EOF errors as this simply means the stream is closing.
		if errors.Is(serr, io.EOF) {
			return struct{}{}, nil
		}
		return struct{}{}, serr
	})

	return closedError(ctx, err)
}

// runBuiltInPolicy runs fn with the built-in actor-not-found retry policy.
// If a local actor is closed, fn runs again at once, one time, before the
// policy waits for its next attempt. A workflow actor's Deactivate deletes
// the actor from the table before it closes the actor, so the second call
// gets the current actor. Without this, each call that gets a workflow actor
// while it deactivates waits for the full policy interval.
// Only a local actor returns a closed error: a remote error is a gRPC status.
func runBuiltInPolicy[T any](ctx context.Context, r *router, fn func(context.Context) (T, error)) (T, error) {
	var retriedClosed bool
	policyRunner := resiliency.NewRunner[T](ctx, r.resiliency.BuiltInPolicy(resiliency.BuiltInActorNotFoundRetries))
	return policyRunner(func(ctx context.Context) (T, error) {
		res, err := fn(ctx)
		if retriedClosed || !targetserrors.IsClosed(err) || ctx.Err() != nil {
			return res, err
		}
		retriedClosed = true
		log.Debugf("Actor was closed during the call, calling the current actor: %v", err)
		rres, rerr := fn(ctx)
		if errors.Is(rerr, actorerrors.ErrCreatingActor) {
			// The type left the table when the actor closed, for example
			// because its worker disconnected. Keep the closed error, so the
			// policy waits for the type to come back to a host.
			return res, err
		}
		return rres, rerr
	})
}

func (r *router) callReminder(ctx context.Context, req *api.Reminder) error {
	if req.ExecuteLocally {
		return r.callLocalReminder(ctx, req)
	}

	wctx, removed, wcancel := req.UntilRemoved(ctx)
	defer wcancel()

	lar, cctx, cancel, err := r.placement.LookupActor(wctx, &api.LookupActorRequest{
		ActorType: req.ActorType,
		ActorID:   req.ActorID,
	})
	if removed() {
		if err == nil {
			cancel(nil)
		}
		log.Debugf("Dropping timer %s: timer was removed", req.Key())
		return backoff.Permanent(actorerrors.ErrTimerFireStale)
	}
	if err != nil {
		return err
	}

	if req.SkipLock || !lar.Local {
		cancel(nil)
	} else {
		defer cancel(nil)
		ctx = cctx
	}

	if !lar.Local {
		// Ownership moved while the fire was in flight and the timer is being
		// deleted with it.
		if req.IsTimer {
			log.Debugf("Dropping timer %s: actor is no longer hosted on this instance", req.Key())
			return backoff.Permanent(actorerrors.ErrTimerFireNotLocal)
		}

		if req.IsRemote {
			return backoff.Permanent(errors.New("remote actor moved"))
		}

		err = r.callRemoteActorReminder(ctx, lar, req)
		status, ok := status.FromError(err)
		if ok && status.Code() == codes.Unavailable {
			return backoff.Permanent(err)
		}
		return err
	}

	return r.callLocalReminder(ctx, req)
}

// callLocalReminder invokes the reminder on this host's actor table.
func (r *router) callLocalReminder(ctx context.Context, req *api.Reminder) error {
	target, err := r.table.GetOrCreate(ctx, req.ActorType, req.ActorID)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		// The type left this host, such as when its worker disconnected:
		// another host can take it. Any other failure is a real one.
		if errors.Is(err, actorerrors.ErrNotRegistered) {
			err = fmt.Errorf("%w: %w", actorerrors.ErrNoCapacity, err)
		}
		return backoff.Permanent(err)
	}

	if req.IsTimer {
		err = target.InvokeTimer(ctx, req)
	} else {
		err = target.InvokeReminder(ctx, req)
	}

	if ctx.Err() != nil || targetserrors.IsClosed(err) {
		return err
	}

	return backoff.Permanent(err)
}

func (r *router) callActor(ctx context.Context, req *internalv1pb.InternalInvokeRequest) (*internalv1pb.InternalInvokeResponse, error) {
	lar, cctx, cancel, err := r.placement.LookupActor(ctx, &api.LookupActorRequest{
		ActorType: req.GetActor().GetActorType(),
		ActorID:   req.GetActor().GetActorId(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to lookup actor: %w", err)
	}

	if lar.Local {
		defer cancel(nil)
		ctx = cctx

		r.stampLocalCallerIdentity(req)

		var resp *internalv1pb.InternalInvokeResponse
		resp, err = r.callLocalActor(ctx, req)
		if err != nil {
			// Don't return permanent errors because of dissemination.
			if ctx.Err() != nil || targetserrors.IsClosed(err) {
				return resp, err
			}

			return resp, backoff.Permanent(err)
		}
		return resp, nil
	}

	cancel(nil)

	// If this is a dapr-dapr call and the actor didn't pass the local check
	// above, it means it has been moved in the meantime.
	if _, isDaprRemote := req.GetMetadata()["X-Dapr-Remote"]; isDaprRemote {
		return nil, backoff.Permanent(errors.New("remote actor moved"))
	}

	res, err := r.callRemoteActor(ctx, lar, req)
	if err == nil {
		return res, nil
	}

	if ctx.Err() != nil {
		return nil, err
	}

	if IsRetryableRemoteError(err) {
		// The pooled connection is not destroyed here because other in-flight
		// calls share it. The caller retries, resolving the actor host again,
		// and reuses the pooled connection for that address and app.
		attempt := resiliency.GetAttempt(ctx)
		return res, fmt.Errorf("failed to invoke target %s after %d retries. Error: %w", lar.Address, attempt-1, err)
	}

	return res, backoff.Permanent(err)
}

// IsRetryableRemoteError reports whether an error from a remote actor call
// is retried by the built-in actor policy, inside the caller's invocation:
// Unavailable (the host is unreachable or the actor is moving) and the
// Internal errors of an actor moved or a placement dissemination in progress.
// An actor method must not answer with these codes for a refusal that only
// the caller's next turn can resolve: the caller would retry while still
// holding its own actor lock.
func IsRetryableRemoteError(err error) bool {
	s, ok := status.FromError(err)
	if !ok {
		return false
	}
	return s.Code() == codes.Unavailable ||
		(s.Code() == codes.Internal &&
			(s.Message() == "error invoke actor method: remote actor moved" ||
				strings.HasSuffix(s.Message(), ": placement is disseminating")))
}

func (r *router) callRemoteActor(ctx context.Context, lar *api.LookupActorResponse, req *internalv1pb.InternalInvokeRequest) (*internalv1pb.InternalInvokeResponse, error) {
	conn, cancel, err := r.grpc.GetGRPCConnection(ctx, lar.Address, lar.AppID, r.namespace)
	if err != nil {
		return nil, err
	}
	defer cancel(false)

	span := diagutils.SpanFromContext(ctx)
	ctx = diag.SpanContextToGRPCMetadata(ctx, span.SpanContext())
	client := internalv1pb.NewServiceInvocationClient(conn)

	res, err := client.CallActor(ctx, req, r.callOptions...)
	if err != nil {
		return nil, err
	}

	if len(res.GetHeaders()["X-Daprerrorresponseheader"].GetValues()) > 0 {
		return res, actorerrors.NewActorError(res)
	}

	return res, nil
}

func (r *router) callRemoteActorReminder(ctx context.Context, lar *api.LookupActorResponse, reminder *api.Reminder) error {
	conn, cancel, err := r.grpc.GetGRPCConnection(ctx, lar.Address, lar.AppID, r.namespace)
	if err != nil {
		return err
	}
	defer cancel(false)

	span := diagutils.SpanFromContext(ctx)
	ctx = diag.SpanContextToGRPCMetadata(ctx, span.SpanContext())
	client := internalv1pb.NewServiceInvocationClient(conn)

	var sourceAppID *string
	if reminder.SourceAppID != "" {
		sourceAppID = &reminder.SourceAppID
	}
	_, err = client.CallActorReminder(ctx, &internalv1pb.Reminder{
		ActorId:        reminder.ActorID,
		ActorType:      reminder.ActorType,
		Name:           reminder.Name,
		Data:           reminder.Data,
		Period:         reminder.Period.String(),
		DueTime:        reminder.DueTime,
		RegisteredTime: timestamppb.New(reminder.RegisteredTime),
		ExpirationTime: timestamppb.New(reminder.ExpirationTime),
		IsTimer:        reminder.IsTimer,
		SkipLock:       reminder.SkipLock,
		SourceAppId:    sourceAppID,
	})

	return err
}

func (r *router) callLocalActor(ctx context.Context, req *internalv1pb.InternalInvokeRequest) (*internalv1pb.InternalInvokeResponse, error) {
	target, err := r.table.GetOrCreate(ctx, req.GetActor().GetActorType(), req.GetActor().GetActorId())
	if err != nil {
		return nil, err
	}

	return target.InvokeMethod(ctx, req)
}

func (r *router) callStream(ctx context.Context,
	req *internalv1pb.InternalInvokeRequest,
	stream func(*internalv1pb.InternalInvokeResponse) (bool, error),
) error {
	lar, ctx, pcancel, err := r.placement.LookupActor(ctx, &api.LookupActorRequest{
		ActorType: req.GetActor().GetActorType(),
		ActorID:   req.GetActor().GetActorId(),
	})
	if err != nil {
		return err
	}
	defer pcancel(nil)

	if !lar.Local {
		// If this is a dapr-dapr call and the actor didn't pass the local check
		// above, it means it has been moved in the meantime
		if _, ok := req.GetMetadata()["X-Dapr-Remote"]; ok {
			return backoff.Permanent(errors.New("remote actor moved"))
		}

		err = r.callRemoteActorStream(ctx, lar, req, stream)
		if err == nil || errors.Is(err, io.EOF) || ctx.Err() != nil {
			return err
		}

		// Mirror the unary call classification: only placement churn is
		// transient. Application errors from the target (e.g. access policy
		// denials, not-found) must not be retried.
		s, ok := status.FromError(err)
		if ok {
			if s.Code() == codes.Unavailable ||
				(s.Code() == codes.Internal &&
					(s.Message() == "error invoke actor method: remote actor moved" ||
						strings.HasSuffix(s.Message(), ": placement is disseminating"))) {
				return err
			}
		}
		return backoff.Permanent(err)
	}

	r.stampLocalCallerIdentity(req)

	err = r.callLocalActorStream(ctx, req, stream)
	// Don't return permanent errors because of dissemination: a closed target
	// (actor deactivated or moved) and context cancellation stay retryable,
	// mirroring the unary callActor local path.
	if err == nil || errors.Is(err, io.EOF) || ctx.Err() != nil || targetserrors.IsClosed(err) {
		return err
	}
	return backoff.Permanent(err)
}

func (r *router) callLocalActorStream(ctx context.Context,
	req *internalv1pb.InternalInvokeRequest,
	stream func(*internalv1pb.InternalInvokeResponse) (bool, error),
) error {
	target, err := r.table.GetOrCreate(ctx, req.GetActor().GetActorType(), req.GetActor().GetActorId())
	if err != nil {
		return err
	}

	return target.InvokeStream(ctx, req, stream)
}

func (r *router) callRemoteActorStream(ctx context.Context,
	lar *api.LookupActorResponse,
	req *internalv1pb.InternalInvokeRequest,
	stream func(*internalv1pb.InternalInvokeResponse) (bool, error),
) error {
	conn, cancel, err := r.grpc.GetGRPCConnection(ctx, lar.Address, lar.AppID, r.namespace)
	if err != nil {
		return err
	}
	defer cancel(false)

	span := diagutils.SpanFromContext(ctx)
	ctx = diag.SpanContextToGRPCMetadata(ctx, span.SpanContext())
	client := internalv1pb.NewServiceInvocationClient(conn)

	rstream, err := client.CallActorStream(ctx, req, r.callOptions...)
	if err != nil {
		return err
	}

	for {
		resp, err := rstream.Recv()
		if err != nil {
			return err
		}

		if ok, err := stream(resp); err != nil || ok {
			return err
		}
	}
}

func (r *router) withContext(ctx context.Context) (context.Context, context.CancelFunc) {
	r.lock.RLock()
	defer r.lock.RUnlock()

	ctx, cancel := context.WithCancelCause(ctx)

	if r.closed {
		cancel(errRouterClosed)
		return ctx, func() { cancel(nil) }
	}

	id := r.idx.Add(1)

	r.ctxs.Store(id, cancel)

	wrappedCancel := func() {
		cancel(nil)
		r.ctxs.Delete(id)
	}

	return ctx, wrappedCancel
}

func (r *router) stampLocalCallerIdentity(req *internalv1pb.InternalInvokeRequest) {
	if req == nil {
		return
	}
	// Preserve identity stamped upstream (e.g. by the CallActor gRPC
	// handler from a remote SPIFFE peer) so a remote-routed-local call
	// keeps the remote caller's identity.
	if workflowacl.CallerAppID(req.GetMetadata()) != "" {
		return
	}
	workflowacl.SetCallerIdentity(req, r.appID, r.namespace)
}
