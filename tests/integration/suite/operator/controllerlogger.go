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

package operator

import (
	"context"
	"testing"

	"github.com/spiffe/go-spiffe/v2/spiffeid"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/kubernetes"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/operator"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(controllerlogger))
}

// controllerlogger ensures that the global controller-runtime logger is set, by
// checking that its logs are written to the operator debug logs. If it is not
// set, controller-runtime prints a stack trace after 30s.
type controllerlogger struct {
	sentry   *sentry.Sentry
	kubeapi  *kubernetes.Kubernetes
	operator *operator.Operator
	logline  *logline.LogLine
}

func (c *controllerlogger) Setup(t *testing.T) []framework.Option {
	c.sentry = sentry.New(t, sentry.WithTrustDomain("integration.test.dapr.io"))

	c.kubeapi = kubernetes.New(t,
		kubernetes.WithBaseOperatorAPI(t,
			spiffeid.RequireTrustDomainFromString("integration.test.dapr.io"),
			"default",
			c.sentry.Port(),
		),
	)

	c.logline = logline.New(t, logline.WithStdoutLineContains("Starting Controller"))

	c.operator = operator.New(t,
		operator.WithNamespace("default"),
		operator.WithKubeconfigPath(c.kubeapi.KubeconfigPath(t)),
		operator.WithTrustAnchorsFile(c.sentry.TrustAnchorsFile(t)),
		operator.WithLogLevel("debug"),
		operator.WithExecOptions(exec.WithStdout(c.logline.Stdout())),
	)

	return []framework.Option{
		framework.WithProcesses(c.logline, c.kubeapi, c.sentry, c.operator),
	}
}

func (c *controllerlogger) Run(t *testing.T, ctx context.Context) {
	c.operator.WaitUntilRunning(t, ctx)
	c.logline.EventuallyFoundAll(t)
}
