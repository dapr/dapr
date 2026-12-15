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

package helm

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/helm"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(keyalgorithm))
}

// keyalgorithm tests that the --ca-key-algorithm argument is only rendered
// when dapr_sentry.tls.keyAlgorithm is set.
type keyalgorithm struct {
	unset *helm.Helm
	set   *helm.Helm
}

func (k *keyalgorithm) Setup(t *testing.T) []framework.Option {
	k.unset = helm.New(t,
		helm.WithGlobalValues("ha.enabled=false"),
		helm.WithShowOnlySentryDeployment(),
	)
	k.set = helm.New(t,
		helm.WithGlobalValues("ha.enabled=false"),
		helm.WithValues("dapr_sentry.tls.keyAlgorithm=ecdsa-p384"),
		helm.WithShowOnlySentryDeployment(),
	)

	return []framework.Option{
		framework.WithProcesses(k.unset, k.set),
	}
}

func (k *keyalgorithm) Run(t *testing.T, ctx context.Context) {
	args := func(h *helm.Helm) string {
		bs, err := io.ReadAll(h.Stdout(t))
		require.NoError(t, err)

		var dep appsv1.Deployment
		for doc := range strings.SplitSeq(string(bs), "---") {
			if strings.Contains(doc, "kind: Deployment") {
				require.NoError(t, yaml.Unmarshal([]byte(doc), &dep))
				break
			}
		}
		require.NotEmpty(t, dep.Spec.Template.Spec.Containers)
		require.Equal(t, "dapr-sentry", dep.Spec.Template.Spec.Containers[0].Name)

		return strings.Join(dep.Spec.Template.Spec.Containers[0].Args, " ")
	}

	require.NotContains(t, args(k.unset), "ca-key-algorithm")
	require.Contains(t, args(k.set), "--ca-key-algorithm=ecdsa-p384")
}
