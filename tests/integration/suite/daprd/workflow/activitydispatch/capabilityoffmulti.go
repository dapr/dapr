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

package activitydispatch

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler/cluster"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler/proxy"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(capabilityoffmulti))
}

// capabilityoffmulti asserts that when three schedulers stop advertising pull
// support, the sidecar says so in one log line which names every scheduler
// once, and not in one line per scheduler.
type capabilityoffmulti struct {
	schedulers *cluster.Cluster
	proxy      *proxy.Proxy
	logline    *logline.LogLine
	workflow   *workflow.Workflow

	off atomic.Bool
}

const (
	capabilityoffmultiAppID   = "pull-capabilityoffmulti"
	capabilityoffmultiWarning = "Pull activity dispatch is configured but not every scheduler in ["
)

func (c *capabilityoffmulti) Setup(t *testing.T) []framework.Option {
	configManifest := `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: pullcapabilityoffmulti
spec:
  workflow:
    maxConcurrentActivityInvocations: 1
    activityDispatchMode: pull
`
	c.schedulers = cluster.New(t, cluster.WithCount(3))
	// The sidecar watches hosts through the proxy, which hands it the address
	// of every scheduler so that it streams to each of them directly.
	c.proxy = proxy.New(t, c.schedulers.SchedulerN(t, 0), proxy.WithWatchHostsResponseFn(func(resp *schedulerv1pb.WatchHostsResponse) {
		hosts := make([]*schedulerv1pb.Host, 0, 3)
		for _, addr := range c.schedulers.Addresses() {
			hosts = append(hosts, &schedulerv1pb.Host{
				Address:           addr,
				SupportsPullSlots: !c.off.Load(),
			})
		}
		resp.Hosts = hosts
	}))
	c.logline = logline.New(t, logline.WithCaptureAll())
	c.workflow = workflow.New(t,
		workflow.WithSchedulerInstance(c.schedulers.SchedulerN(t, 0)),
		workflow.WithSchedulerAddress(c.proxy.Address()),
		workflow.WithSigning(false),
		workflow.WithDaprdOptions(0,
			daprd.WithConfigManifests(t, configManifest),
			daprd.WithAppID(capabilityoffmultiAppID),
			daprd.WithExecOptions(
				exec.WithStdout(c.logline.Stdout()),
				exec.WithStderr(c.logline.Stderr()),
			),
		),
	)

	return []framework.Option{
		framework.WithProcesses(c.logline, c.schedulers, c.proxy, c.workflow),
	}
}

func (c *capabilityoffmulti) Run(t *testing.T, ctx context.Context) {
	c.schedulers.WaitUntilRunning(t, ctx)
	c.workflow.WaitUntilRunning(t, ctx)

	c.workflow.Registry().AddWorkflowN("single", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallActivity("noop").Await(nil)
	})
	c.workflow.Registry().AddActivityN("noop", func(ctx task.ActivityContext) (any, error) {
		return nil, nil
	})

	// One workflow run with pull dispatch, so that the sidecar has its actor
	// types and streams in place before the schedulers change.
	client := c.workflow.BackendClient(t, ctx)
	id, err := client.ScheduleNewWorkflow(ctx, "single", api.WithStartTime(time.Now()))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	assert.False(t, c.logline.Contains(capabilityoffmultiWarning))

	c.off.Store(true)
	c.proxy.DropWatchHosts()
	c.logline.EventuallyContains(t, capabilityoffmultiWarning, time.Second*20, time.Millisecond*10)

	// A second run, by regular dispatch, is done after the streams to every
	// scheduler have started again, and so after anything they log.
	id, err = client.ScheduleNewWorkflow(ctx, "single", api.WithStartTime(time.Now()))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)

	var warnings []string
	for line := range strings.SplitSeq(string(c.logline.StdoutBuffer()), "\n") {
		if strings.Contains(line, capabilityoffmultiWarning) {
			warnings = append(warnings, line)
		}
	}
	require.Len(t, warnings, 1, "the warning is logged once: %v", warnings)

	_, named, _ := strings.Cut(warnings[0], capabilityoffmultiWarning)
	named, _, _ = strings.Cut(named, "]")
	assert.ElementsMatch(t, c.schedulers.Addresses(), strings.Fields(named), "the warning names every scheduler once")
}
