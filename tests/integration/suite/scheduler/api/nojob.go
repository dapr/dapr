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

package api

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(nojob))
}

// nojob tests that a ScheduleJob request without a job is rejected with
// InvalidArgument and does not take the scheduler down.
type nojob struct {
	scheduler *scheduler.Scheduler
}

func (n *nojob) Setup(t *testing.T) []framework.Option {
	n.scheduler = scheduler.New(t)

	return []framework.Option{
		framework.WithProcesses(n.scheduler),
	}
}

func (n *nojob) Run(t *testing.T, ctx context.Context) {
	n.scheduler.WaitUntilRunning(t, ctx)

	client := n.scheduler.Client(t, ctx)

	meta := &schedulerv1pb.JobMetadata{
		AppId:     "foo",
		Namespace: "default",
		Target: &schedulerv1pb.JobTargetMetadata{
			Type: &schedulerv1pb.JobTargetMetadata_Job{Job: new(schedulerv1pb.TargetJob)},
		},
	}

	_, err := client.ScheduleJob(ctx, &schedulerv1pb.ScheduleJobRequest{
		Name:     "test",
		Metadata: meta,
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err), err)

	// The scheduler must still be serving.
	_, err = client.ScheduleJob(ctx, &schedulerv1pb.ScheduleJobRequest{
		Name:     "test",
		Job:      &schedulerv1pb.Job{Schedule: new("@daily")},
		Metadata: meta,
	})
	require.NoError(t, err)
	_, err = client.GetJob(ctx, &schedulerv1pb.GetJobRequest{
		Name:     "test",
		Metadata: meta,
	})
	require.NoError(t, err)
}
