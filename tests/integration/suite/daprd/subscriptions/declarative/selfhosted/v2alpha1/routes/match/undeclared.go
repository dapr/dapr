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

package match

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(undeclared))
}

// undeclared tests that daprd exits with an error, instead of hanging at
// startup, when a subscription rule match calls an undeclared function.
type undeclared struct {
	daprd   *daprd.Daprd
	logline *logline.LogLine
}

func (u *undeclared) Setup(t *testing.T) []framework.Option {
	u.logline = logline.New(t,
		logline.WithStdoutLineContains(
			"Fatal error from runtime: failed to load declarative subscriptions:",
			"undeclared reference to 'startsWit'",
		),
	)

	u.daprd = daprd.New(t,
		daprd.WithResourceFiles(`
apiVersion: dapr.io/v2alpha1
kind: Subscription
metadata:
 name: sub
spec:
 pubsubname: mypub
 topic: a
 routes:
  default: /a
  rules:
  - path: /b
    match: event.type.startsWit("a")
`),
		daprd.WithExecOptions(
			exec.WithExitCode(1),
			exec.WithRunError(func(t *testing.T, err error) {
				require.ErrorContains(t, err, "exit status 1")
			}),
			exec.WithStdout(u.logline.Stdout()),
		),
	)

	return []framework.Option{
		framework.WithProcesses(u.logline, u.daprd),
	}
}

func (u *undeclared) Run(t *testing.T, ctx context.Context) {
	assert.Eventually(t, u.logline.FoundAll, time.Second*15, time.Millisecond*10)
}
