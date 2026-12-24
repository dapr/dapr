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

package kubernetes

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/kubernetes"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/dapr/utils"
)

func init() {
	suite.Register(new(controllerlogger))
}

// controllerlogger ensures that the global controller-runtime logger is set, by
// checking that its logs are written to the scheduler debug logs. If it is not
// set, controller-runtime prints a stack trace after 30s.
type controllerlogger struct {
	sentry    *sentry.Sentry
	scheduler *scheduler.Scheduler
	kubeapi   *kubernetes.Kubernetes
	logline   *logline.LogLine
}

func (c *controllerlogger) Setup(t *testing.T) []framework.Option {
	// Skip windows as test requires a resolvconf lookup.
	os.SkipWindows(t)

	tld, err := utils.GetKubeClusterDomain()
	require.NoError(t, err)

	c.sentry = sentry.New(t,
		sentry.WithTrustDomain(tld),
	)

	c.kubeapi = kubernetes.New(t,
		kubernetes.WithNamespacedPodList(t, "default", &corev1.PodList{TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"}}),
		kubernetes.WithClusterNamespaceList(t, &corev1.NamespaceList{
			Items: []corev1.Namespace{{
				TypeMeta:   metav1.TypeMeta{Kind: "Namespace", APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{Name: "default"},
			}},
		}),
	)

	c.logline = logline.New(t, logline.WithStdoutLineContains("Starting Controller"))

	c.scheduler = scheduler.New(t,
		scheduler.WithSentry(c.sentry),
		scheduler.WithKubeconfig(c.kubeapi.KubeconfigPath(t)),
		scheduler.WithMode("kubernetes"),
		scheduler.WithID("dapr-scheduler-server-0"),
		scheduler.WithLogLevel("debug"),
		scheduler.WithLogLineStdout(c.logline),
	)

	return []framework.Option{
		framework.WithProcesses(c.logline, c.sentry, c.kubeapi, c.scheduler),
	}
}

func (c *controllerlogger) Run(t *testing.T, ctx context.Context) {
	c.scheduler.WaitUntilRunning(t, ctx)
	c.logline.EventuallyFoundAll(t)
}
