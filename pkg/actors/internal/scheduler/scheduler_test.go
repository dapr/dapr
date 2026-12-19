/*
Copyright 2026 The Dapr Authors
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

package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/dapr/dapr/pkg/actors/api"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
)

type fakeSchedulerClient struct {
	schedulerv1pb.SchedulerClient
	getJobResp   *schedulerv1pb.GetJobResponse
	listJobsResp *schedulerv1pb.ListJobsResponse
}

func (f *fakeSchedulerClient) GetJob(_ context.Context, _ *schedulerv1pb.GetJobRequest, _ ...grpc.CallOption) (*schedulerv1pb.GetJobResponse, error) {
	return f.getJobResp, nil
}

func (f *fakeSchedulerClient) ListJobs(_ context.Context, _ *schedulerv1pb.ListJobsRequest, _ ...grpc.CallOption) (*schedulerv1pb.ListJobsResponse, error) {
	return f.listJobsResp, nil
}

func TestParseExpirationTime(t *testing.T) {
	t.Run("nil ttl returns zero time", func(t *testing.T) {
		exp, err := parseExpirationTime(&schedulerv1pb.Job{})
		require.NoError(t, err)
		assert.True(t, exp.IsZero())
	})

	t.Run("rfc3339 ttl", func(t *testing.T) {
		ttl := "2552-01-01T00:00:00Z"
		exp, err := parseExpirationTime(&schedulerv1pb.Job{Ttl: &ttl})
		require.NoError(t, err)
		assert.Equal(t, time.Date(2552, 1, 1, 0, 0, 0, 0, time.UTC), exp)
	})

	t.Run("duration ttl relative to rfc3339 dueTime", func(t *testing.T) {
		due := "2026-12-18T12:00:00Z"
		ttl := "31536000000000ns"
		exp, err := parseExpirationTime(&schedulerv1pb.Job{DueTime: &due, Ttl: &ttl})
		require.NoError(t, err)
		expected := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).Add(31536000000000 * time.Nanosecond)
		assert.Equal(t, expected, exp)
	})

	t.Run("iso8601 duration ttl relative to rfc3339 dueTime", func(t *testing.T) {
		due := "2026-12-18T12:00:00Z"
		ttl := "PT30S"
		exp, err := parseExpirationTime(&schedulerv1pb.Job{DueTime: &due, Ttl: &ttl})
		require.NoError(t, err)
		expected := time.Date(2026, 12, 18, 12, 0, 30, 0, time.UTC)
		assert.Equal(t, expected, exp)
	})

	t.Run("duration ttl without dueTime uses current time", func(t *testing.T) {
		ttl := "10s"
		before := time.Now()
		exp, err := parseExpirationTime(&schedulerv1pb.Job{Ttl: &ttl})
		after := time.Now()
		require.NoError(t, err)
		assert.False(t, exp.Before(before.Add(10*time.Second)))
		assert.False(t, exp.After(after.Add(10*time.Second)))
	})

	t.Run("invalid ttl returns error", func(t *testing.T) {
		ttl := "not-a-valid-ttl"
		exp, err := parseExpirationTime(&schedulerv1pb.Job{Ttl: &ttl})
		require.Error(t, err)
		assert.True(t, exp.IsZero())
	})
}

func TestGetAndListDurationTTL(t *testing.T) {
	due := "2026-12-18T12:00:00Z"
	ttl := "31536000000000ns"
	expectedExp := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).Add(31536000000000 * time.Nanosecond)

	client := &fakeSchedulerClient{
		getJobResp: &schedulerv1pb.GetJobResponse{
			Job: &schedulerv1pb.Job{
				DueTime: &due,
				Ttl:     &ttl,
			},
		},
		listJobsResp: &schedulerv1pb.ListJobsResponse{
			Jobs: []*schedulerv1pb.NamedJob{
				{
					Name: "rem1",
					Job: &schedulerv1pb.Job{
						DueTime: &due,
						Ttl:     &ttl,
					},
					Metadata: &schedulerv1pb.JobMetadata{
						Target: &schedulerv1pb.JobTargetMetadata{
							Type: &schedulerv1pb.JobTargetMetadata_Actor{
								Actor: &schedulerv1pb.TargetActorReminder{
									Id:   "id1",
									Type: "type1",
								},
							},
						},
					},
				},
			},
		},
	}

	s := New(Options{
		Namespace: "default",
		AppID:     "app1",
		Client:    client,
	})

	got, err := s.Get(t.Context(), &api.GetReminderRequest{
		ActorType: "type1",
		ActorID:   "id1",
		Name:      "rem1",
	})
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, expectedExp, got.ExpirationTime)

	listed, err := s.List(t.Context(), &api.ListRemindersRequest{
		ActorType: "type1",
	})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, expectedExp, listed[0].ExpirationTime)
}
