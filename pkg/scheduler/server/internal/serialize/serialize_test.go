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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/security/fake"
)

func Test_buildJobName(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		req     Request
		expName string
		expErr  bool
	}{
		"nil meta should return error": {
			req: &schedulerv1pb.ScheduleJobRequest{
				Name:     "test",
				Metadata: nil,
			},
			expName: "",
			expErr:  true,
		},
		"meta with nil target should return error": {
			req: &schedulerv1pb.ScheduleJobRequest{
				Name:     "test",
				Metadata: new(schedulerv1pb.JobMetadata),
			},
			expName: "",
			expErr:  true,
		},
		"job meta should return concatenated name": {
			req: &schedulerv1pb.ScheduleJobRequest{
				Name: "test",
				Metadata: &schedulerv1pb.JobMetadata{
					Namespace: "myns", AppId: "myapp",
					Target: &schedulerv1pb.JobTargetMetadata{
						Type: &schedulerv1pb.JobTargetMetadata_Job{
							Job: new(schedulerv1pb.TargetJob),
						},
					},
				},
			},
			expName: "app||myns||myapp||test",
			expErr:  false,
		},
		"nil job meta should return concatenated name": {
			req: &schedulerv1pb.ScheduleJobRequest{
				Name: "test",
				Metadata: &schedulerv1pb.JobMetadata{
					Namespace: "myns", AppId: "myapp",
					Target: &schedulerv1pb.JobTargetMetadata{
						Type: &schedulerv1pb.JobTargetMetadata_Job{
							Job: nil,
						},
					},
				},
			},
			expName: "app||myns||myapp||test",
			expErr:  false,
		},
		"actor meta should return concatenated name": {
			req: &schedulerv1pb.ScheduleJobRequest{
				Name: "test",
				Metadata: &schedulerv1pb.JobMetadata{
					Namespace: "myns", AppId: "myapp",
					Target: &schedulerv1pb.JobTargetMetadata{
						Type: &schedulerv1pb.JobTargetMetadata_Actor{
							Actor: &schedulerv1pb.TargetActorReminder{
								Type: "myactortype", Id: "myactorid",
							},
						},
					},
				},
			},
			expName: "actorreminder||myns||myactortype||myactorid||test",
			expErr:  false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := buildJobName(test.req)
			assert.Equal(t, test.expErr, err != nil)
			assert.Equal(t, test.expName, got)
		})
	}
}

func Test_validateActorType(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"myactortype":                   false,
		"dapr.internal.ns.app.workflow": false,
		"":                              false,
		"a|b":                           false,
		"|a":                            false,
		"T||x":                          true,
		"T|":                            true,
		"|":                             true,
		"||":                            true,
		"dapr.internal.ns.app.workflow||x.workflow": true,
	}

	for actorType, expErr := range tests {
		t.Run(actorType, func(t *testing.T) {
			t.Parallel()
			err := validateActorType(actorType)
			assert.Equal(t, expErr, err != nil, "%v", err)
			if expErr {
				assert.Equal(t, codes.InvalidArgument, status.Code(err))
			}
		})
	}
}

func Test_FromRequest(t *testing.T) {
	t.Parallel()

	actorMeta := func(actorType string) *schedulerv1pb.JobMetadata {
		return &schedulerv1pb.JobMetadata{
			Namespace: "ns", AppId: "app",
			Target: &schedulerv1pb.JobTargetMetadata{
				Type: &schedulerv1pb.JobTargetMetadata_Actor{
					Actor: &schedulerv1pb.TargetActorReminder{Type: actorType, Id: "a||b"},
				},
			},
		}
	}

	s := New(Options{Security: fake.New().WithMTLSEnabled(false)})

	t.Run("scheduling on an actor type which cannot be delimited should error", func(t *testing.T) {
		t.Parallel()
		for _, actorType := range []string{"T||x", "T|"} {
			_, err := s.FromRequest(t.Context(), &schedulerv1pb.ScheduleJobRequest{
				Name: "test", Metadata: actorMeta(actorType),
			})
			assert.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		}
	})

	t.Run("the delimiter in the actor ID and name is allowed", func(t *testing.T) {
		t.Parallel()
		job, err := s.FromRequest(t.Context(), &schedulerv1pb.ScheduleJobRequest{
			Name: "c||d", Metadata: actorMeta("T"),
		})
		require.NoError(t, err)
		assert.Equal(t, "actorreminder||ns||T||a||b||c||d", job.Name())
	})

	t.Run("a stored job on such an actor type can still be read and deleted", func(t *testing.T) {
		t.Parallel()
		job, err := s.FromRequest(t.Context(), &schedulerv1pb.GetJobRequest{
			Name: "test", Metadata: actorMeta("T||x"),
		})
		require.NoError(t, err)
		assert.Equal(t, "actorreminder||ns||T||x||a||b||test", job.Name())

		job, err = s.FromRequest(t.Context(), &schedulerv1pb.DeleteJobRequest{
			Name: "test", Metadata: actorMeta("T|"),
		})
		require.NoError(t, err)
		assert.Equal(t, "actorreminder||ns||T|||a||b||test", job.Name())
	})
}

// watchStream is a WatchJobs server stream whose first received message is
// the given initial request.
type watchStream struct {
	schedulerv1pb.Scheduler_WatchJobsServer
	initial *schedulerv1pb.WatchJobsRequestInitial
}

func (w *watchStream) Context() context.Context { return context.Background() }

func (w *watchStream) Recv() (*schedulerv1pb.WatchJobsRequest, error) {
	return &schedulerv1pb.WatchJobsRequest{
		WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Initial{Initial: w.initial},
	}, nil
}

func Test_FromWatch(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		actorTypes []string
		expCode    codes.Code
	}{
		"no actor types":                         {actorTypes: nil, expCode: codes.OK},
		"actor types which can be delimited":     {actorTypes: []string{"T", "a|b", "|a"}, expCode: codes.OK},
		"an actor type containing the delimiter": {actorTypes: []string{"T", "T||x"}, expCode: codes.InvalidArgument},
		"an actor type ending in a pipe":         {actorTypes: []string{"T|"}, expCode: codes.InvalidArgument},
	}

	s := New(Options{Security: fake.New().WithMTLSEnabled(false)})
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			initial, err := s.FromWatch(&watchStream{initial: &schedulerv1pb.WatchJobsRequestInitial{
				Namespace: "ns", AppId: "app", ActorTypes: test.actorTypes,
			}})
			assert.Equal(t, test.expCode, status.Code(err), "%v", err)
			if test.expCode == codes.OK {
				assert.Equal(t, test.actorTypes, initial.GetActorTypes())
			}
		})
	}
}

func Test_KeyFromMetadata(t *testing.T) {
	t.Parallel()

	actorMeta := func(actorType, actorID string) *schedulerv1pb.JobMetadata {
		return &schedulerv1pb.JobMetadata{
			Namespace: "ns", AppId: "app",
			Target: &schedulerv1pb.JobTargetMetadata{
				Type: &schedulerv1pb.JobTargetMetadata_Actor{
					Actor: &schedulerv1pb.TargetActorReminder{Type: actorType, Id: actorID},
				},
			},
		}
	}
	jobMeta := &schedulerv1pb.JobMetadata{
		Namespace: "ns", AppId: "app",
		Target: &schedulerv1pb.JobTargetMetadata{
			Type: &schedulerv1pb.JobTargetMetadata_Job{Job: new(schedulerv1pb.TargetJob)},
		},
	}

	tests := map[string]struct {
		meta     *schedulerv1pb.JobMetadata
		asPrefix bool
		exp      string
	}{
		"actor with id":              {meta: actorMeta("type", "id"), exp: "actorreminder||ns||type||id||"},
		"actor with id as prefix":    {meta: actorMeta("type", "id"), asPrefix: true, exp: "actorreminder||ns||type||id"},
		"actor without id":           {meta: actorMeta("type", ""), exp: "actorreminder||ns||type||"},
		"actor without id as prefix": {meta: actorMeta("type", ""), asPrefix: true, exp: "actorreminder||ns||type||"},
		"job":                        {meta: jobMeta, exp: "app||ns||app||"},
		"job as prefix":              {meta: jobMeta, asPrefix: true, exp: "app||ns||app||"},
		"internal type without id":   {meta: actorMeta("dapr.internal.ns.app.workflow", ""), asPrefix: true, exp: "actorreminder||ns||dapr.internal.ns.app.workflow||"},
	}

	s := New(Options{Security: fake.New().WithMTLSEnabled(false)})
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := s.KeyFromMetadata(t.Context(), test.meta, test.asPrefix)
			require.NoError(t, err)
			assert.Equal(t, test.exp, got)
		})
	}

	t.Run("a type prefix query cannot reach another actor type's keys", func(t *testing.T) {
		t.Parallel()
		internal, err := buildJobName(&schedulerv1pb.ScheduleJobRequest{
			Name:     "new-event",
			Metadata: actorMeta("dapr.internal.ns.app.workflow", "instance1"),
		})
		require.NoError(t, err)
		assert.Equal(t, "actorreminder||ns||dapr.internal.ns.app.workflow||instance1||new-event", internal)

		prefix, err := s.KeyFromMetadata(t.Context(), actorMeta("dapr", ""), true)
		require.NoError(t, err)
		assert.False(t, strings.HasPrefix(internal, prefix), "prefix %q must not match %q", prefix, internal)

		prefix, err = s.KeyFromMetadata(t.Context(), actorMeta("dapr.internal.ns.app.workflow", "inst"), true)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(internal, prefix), "an ID prefix on the exact type still matches")
	})
}
