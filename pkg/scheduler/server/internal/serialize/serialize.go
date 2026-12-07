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

package serialize

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/authz"
	"github.com/dapr/dapr/pkg/security"
)

type Options struct {
	Security security.Handler
}

type Serializer struct {
	authz *authz.Authz
}

type Request = authz.Request

type Job struct {
	name string
	meta *anypb.Any
}

func New(opts Options) *Serializer {
	return &Serializer{
		authz: authz.New(authz.Options{
			Security: opts.Security,
		}),
	}
}

func (s *Serializer) FromRequest(ctx context.Context, req Request) (*Job, error) {
	if err := s.authz.Job(ctx, req); err != nil {
		return nil, err
	}

	// Only the actor type of a new job is validated so that a job already
	// stored under such a type can still be read and deleted.
	if _, ok := req.(*schedulerv1pb.ScheduleJobRequest); ok {
		if actor := req.GetMetadata().GetTarget().GetActor(); actor != nil {
			if err := validateActorType(actor.GetType()); err != nil {
				return nil, err
			}
		}
	}

	meta, err := anypb.New(req.GetMetadata())
	if err != nil {
		return nil, err
	}

	name, err := buildJobName(req)
	if err != nil {
		return nil, err
	}

	return &Job{
		meta: meta,
		name: name,
	}, nil
}

func (s *Serializer) KeyFromMetadata(ctx context.Context, req *schedulerv1pb.JobMetadata, asPrefix bool) (string, error) {
	if err := s.authz.Metadata(ctx, req); err != nil {
		return "", err
	}

	var str string
	switch t := req.GetTarget(); t.GetType().(type) {
	case *schedulerv1pb.JobTargetMetadata_Actor:
		// The actor type is always delimited so a prefix query can only be
		// a prefix of the actor ID: authorization checks the literal type,
		// so an undelimited type would let "dapr" match every
		// "dapr.internal.<ns>.<app>.*" key in the namespace.
		actor := t.GetActor()
		str = joinStrings("actorreminder", req.GetNamespace(), actor.GetType()) + "||"
		if len(actor.GetId()) > 0 {
			str += actor.GetId()
			if !asPrefix {
				str += "||"
			}
		}
	case *schedulerv1pb.JobTargetMetadata_Job:
		// asPrefix only applies to actor IDs. An undelimited app ID would
		// match every other app in the namespace whose ID it prefixes.
		str = joinStrings("app", req.GetNamespace(), req.GetAppId()) + "||"
	default:
		return "", fmt.Errorf("unknown job type: %v", t)
	}

	return str, nil
}

func (s *Serializer) FromWatch(stream schedulerv1pb.Scheduler_WatchJobsServer) (*schedulerv1pb.WatchJobsRequestInitial, error) {
	req, err := stream.Recv()
	if err != nil {
		return nil, err
	}

	initial := req.GetInitial()
	if initial == nil {
		return nil, errors.New("initial request is required on stream connection")
	}

	if err := s.authz.WatchInitial(stream.Context(), initial); err != nil {
		return nil, err
	}

	for _, actorType := range initial.GetActorTypes() {
		if err := validateActorType(actorType); err != nil {
			return nil, err
		}
	}

	typesImpl := make(map[schedulerv1pb.JobTargetType]struct{})
	for _, t := range initial.GetAcceptJobTypes() {
		if _, ok := typesImpl[t]; ok {
			return nil, fmt.Errorf("duplicate target type specified: %s", t)
		}
		typesImpl[t] = struct{}{}
	}

	// Mirrors the prefix derivation in pool/loops/stream: a watch that maps
	// to no deliverable prefix can never receive a job and the cron rejects
	// its registration, so refuse it here where the caller is told why.
	if len(typesImpl) > 0 {
		_, jobs := typesImpl[schedulerv1pb.JobTargetType_JOB_TARGET_TYPE_JOB]
		_, reminders := typesImpl[schedulerv1pb.JobTargetType_JOB_TARGET_TYPE_ACTOR_REMINDER]
		if !jobs && (!reminders || len(initial.GetActorTypes()) == 0) {
			return nil, errors.New("watch accepts no job type that can be delivered: actor reminders require at least one actor type")
		}
	}

	return initial, nil
}

func (j *Job) Name() string {
	return j.name
}

func (j *Job) Metadata() *anypb.Any {
	return j.meta
}

// PrefixFromMetadata returns the job key prefix (including the trailing "||"
// delimiter) for a single stored job's metadata, without performing
// authorization. The full job key equals this prefix concatenated with the
// reminder/job name, so trimming this prefix from a key recovers that name.
// This is robust even when the actor type or id themselves contain "||",
// unlike re-splitting the key.
func PrefixFromMetadata(meta *schedulerv1pb.JobMetadata) (string, error) {
	switch t := meta.GetTarget(); t.GetType().(type) {
	case *schedulerv1pb.JobTargetMetadata_Actor:
		actor := t.GetActor()
		return joinStrings("actorreminder", meta.GetNamespace(), actor.GetType(), actor.GetId()) + "||", nil
	case *schedulerv1pb.JobTargetMetadata_Job:
		return joinStrings("app", meta.GetNamespace(), meta.GetAppId()) + "||", nil
	default:
		return "", fmt.Errorf("unknown job type: %v", t)
	}
}

func buildJobName(req Request) (string, error) {
	name := req.GetName()
	meta := req.GetMetadata()

	switch t := meta.GetTarget(); t.GetType().(type) {
	case *schedulerv1pb.JobTargetMetadata_Actor:
		actor := t.GetActor()
		return ActorReminderKey(meta.GetNamespace(), actor.GetType(), actor.GetId(), name), nil
	case *schedulerv1pb.JobTargetMetadata_Job:
		return joinStrings("app", meta.GetNamespace(), meta.GetAppId(), name), nil
	default:
		return "", fmt.Errorf("unknown job type: %v", t)
	}
}

// ActorReminderKey returns the stored job key of an actor reminder.
func ActorReminderKey(namespace, actorType, actorID, name string) string {
	return joinStrings("actorreminder", namespace, actorType, actorID, name)
}

// validateActorType rejects an actor type which cannot be delimited in a job
// key. The type is followed by "||" both in the key of a reminder and in the
// deliverable prefix a stream registers for each actor type it hosts, while
// triggers are routed by the exact type. A type containing "||", or ending in
// "|", makes those disagree: the key of a reminder on "T||x" or "T|" starts
// with the prefix registered for "T", and a stream hosting "T||x" or "T|"
// registers a prefix matching reminders on "T". Such a reminder is never
// delivered but, as its prefix is registered, retried immediately, forever.
// Actor IDs and names may contain "||" as neither prefix nor route depend on
// them.
func validateActorType(actorType string) error {
	if strings.Contains(actorType, "||") || strings.HasSuffix(actorType, "|") {
		return status.Errorf(codes.InvalidArgument, "actor type %q must not contain '||' or end with '|'", actorType)
	}
	return nil
}

func joinStrings(ss ...string) string {
	return strings.Join(ss, "||")
}
