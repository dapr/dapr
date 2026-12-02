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

package getconfiguration

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"

	configapi "github.com/dapr/dapr/pkg/apis/configuration/v1alpha1"
	operatorv1 "github.com/dapr/dapr/pkg/proto/operator/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/kubernetes"
	"github.com/dapr/dapr/tests/integration/framework/process/operator"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(terminatedpod))
}

// terminatedpod tests that a Succeeded or Failed pod does not keep the
// configuration in its dapr.io/config annotation assigned to its app.
type terminatedpod struct {
	sentry   *sentry.Sentry
	operator *operator.Operator
}

func (p *terminatedpod) Setup(t *testing.T) []framework.Option {
	p.sentry = sentry.New(t, sentry.WithTrustDomain("integration.test.dapr.io"))

	configType := metav1.TypeMeta{APIVersion: "dapr.io/v1alpha1", Kind: "Configuration"}
	configs := &configapi.ConfigurationList{
		TypeMeta: metav1.TypeMeta{APIVersion: "dapr.io/v1alpha1", Kind: "ConfigurationList"},
		Items: []configapi.Configuration{
			{TypeMeta: configType, ObjectMeta: metav1.ObjectMeta{Name: "myconfig", Namespace: "default"}},
			{TypeMeta: configType, ObjectMeta: metav1.ObjectMeta{Name: "otherconfig", Namespace: "default"}},
		},
	}

	pod := func(name, appID, config string, phase corev1.PodPhase) corev1.Pod {
		pod := kubernetes.DaprPod("default", name, appID, config)
		pod.Status.Phase = phase
		return pod
	}
	pods := []corev1.Pod{
		// myapp was rolled out from otherconfig to myconfig, and a failed pod
		// from before the rollout is still there.
		pod("myapp-new", "myapp", "myconfig", corev1.PodRunning),
		pod("myapp-old", "myapp", "otherconfig", corev1.PodFailed),
		pod("doneapp", "doneapp", "myconfig", corev1.PodSucceeded),
	}

	// Serves the pods honouring the label and field selectors of the request,
	// as the API server does.
	listPods := func(w http.ResponseWriter, r *http.Request) {
		byLabel, err := labels.Parse(r.URL.Query().Get("labelSelector"))
		assert.NoError(t, err)
		byField, err := fields.ParseSelector(r.URL.Query().Get("fieldSelector"))
		assert.NoError(t, err)

		list := corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}}
		for _, pod := range pods {
			if byLabel.Matches(labels.Set(pod.Labels)) &&
				byField.Matches(fields.Set{"status.phase": string(pod.Status.Phase)}) {
				list.Items = append(list.Items, pod)
			}
		}
		w.Header().Add("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(list))
	}

	kubeapi := kubernetes.New(t,
		kubernetes.WithBaseOperatorAPI(t,
			spiffeid.RequireTrustDomainFromString("integration.test.dapr.io"),
			"default",
			p.sentry.Port(),
		),
		kubernetes.WithClusterDaprConfigurationList(t, configs),
		// Must come after WithBaseOperatorAPI, which serves empty pod lists.
		kubernetes.WithPath("/api/v1/pods", listPods),
		kubernetes.WithPath("/api/v1/namespaces/default/pods", listPods),
	)

	p.operator = operator.New(t,
		operator.WithNamespace("default"),
		operator.WithKubeconfigPath(kubeapi.KubeconfigPath(t)),
		operator.WithTrustAnchorsFile(p.sentry.TrustAnchorsFile(t)),
	)

	return []framework.Option{
		framework.WithProcesses(p.sentry, kubeapi, p.operator),
	}
}

func (p *terminatedpod) Run(t *testing.T, ctx context.Context) {
	p.sentry.WaitUntilRunning(t, ctx)
	p.operator.WaitUntilRunning(t, ctx)

	get := func(appID, config string) error {
		_, err := p.operator.Dial(t, ctx, p.sentry, appID).GetConfiguration(ctx, &operatorv1.GetConfigurationRequest{
			Name:      config,
			Namespace: "default",
		})
		return err
	}

	t.Run("app gets the configuration of its running pod", func(t *testing.T) {
		require.NoError(t, get("myapp", "myconfig"))
	})

	t.Run("app cannot get the configuration of its failed pod", func(t *testing.T) {
		assert.Equal(t, codes.PermissionDenied, status.Code(get("myapp", "otherconfig")))
	})

	t.Run("app with only a succeeded pod cannot get any configuration", func(t *testing.T) {
		assert.Equal(t, codes.PermissionDenied, status.Code(get("doneapp", "myconfig")))
	})
}
