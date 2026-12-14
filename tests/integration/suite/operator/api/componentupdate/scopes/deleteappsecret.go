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

package scopes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dapr/dapr/pkg/apis/common"
	compapi "github.com/dapr/dapr/pkg/apis/components/v1alpha1"
	operatorv1 "github.com/dapr/dapr/pkg/proto/operator/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/kubernetes"
	"github.com/dapr/dapr/tests/integration/framework/process/kubernetes/store"
	"github.com/dapr/dapr/tests/integration/framework/process/operator"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(deleteappsecret))
}

// deleteappsecret tests that the DELETED event sent to an app removed from a
// component's scopes does not carry the component's resolved secrets, while
// an app still in the scopes keeps receiving them.
type deleteappsecret struct {
	sentry     *sentry.Sentry
	components *store.Store
	secrets    *store.Store
	kubeapi    *kubernetes.Kubernetes
	operator   *operator.Operator
}

func (d *deleteappsecret) Setup(t *testing.T) []framework.Option {
	d.sentry = sentry.New(t, sentry.WithTrustDomain("integration.test.dapr.io"))

	d.components = store.New(metav1.GroupVersionKind{
		Group:   "dapr.io",
		Version: "v1alpha1",
		Kind:    "Component",
	})
	d.secrets = store.New(metav1.GroupVersionKind{Version: "v1", Kind: "Secret"})
	d.kubeapi = kubernetes.New(t,
		kubernetes.WithBaseOperatorAPI(t,
			spiffeid.RequireTrustDomainFromString("integration.test.dapr.io"),
			"default",
			d.sentry.Port(),
		),
		kubernetes.WithClusterDaprComponentListFromStore(t, d.components),
		kubernetes.WithClusterSecretListFromStore(t, d.secrets),
	)

	d.operator = operator.New(t,
		operator.WithNamespace("default"),
		operator.WithKubeconfigPath(d.kubeapi.KubeconfigPath(t)),
		operator.WithTrustAnchorsFile(d.sentry.TrustAnchorsFile(t)),
	)

	return []framework.Option{
		framework.WithProcesses(d.sentry, d.kubeapi, d.operator),
	}
}

func (d *deleteappsecret) Run(t *testing.T, ctx context.Context) {
	d.sentry.WaitUntilRunning(t, ctx)
	d.operator.WaitUntilRunning(t, ctx)

	const password = "the-redis-password"

	secret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: "redis-secret", Namespace: "default", ResourceVersion: "1"},
		Data:       map[string][]byte{"password": []byte(password)},
	}
	d.secrets.Add(secret)
	d.kubeapi.Informer().Modify(t, secret)

	comp := &compapi.Component{
		TypeMeta:   metav1.TypeMeta{APIVersion: "dapr.io/v1alpha1", Kind: "Component"},
		ObjectMeta: metav1.ObjectMeta{Name: "mycomponent", Namespace: "default", ResourceVersion: "1"},
		Spec: compapi.ComponentSpec{
			Type:    "state.redis",
			Version: "v1",
			Metadata: []common.NameValuePair{{
				Name:         "redisPassword",
				SecretKeyRef: common.SecretKeyRef{Name: "redis-secret", Key: "password"},
			}},
		},
		Scoped: common.Scoped{Scopes: []string{"myapp", "app1"}},
	}
	d.components.Add(comp)
	d.kubeapi.Informer().Modify(t, comp)

	// resolvedPassword returns the redisPassword the operator resolved into
	// the component manifest, empty if it resolved none.
	resolvedPassword := func(t require.TestingT, manifest []byte) string {
		var got compapi.Component
		require.NoError(t, json.Unmarshal(manifest, &got))
		require.Len(t, got.Spec.Metadata, 1)
		plain, err := base64.StdEncoding.DecodeString(got.Spec.Metadata[0].Value.String())
		require.NoError(t, err)
		return string(plain)
	}

	myapp := d.operator.Dial(t, ctx, d.sentry, "myapp")
	app1 := d.operator.Dial(t, ctx, d.sentry, "app1")

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		resp, err := myapp.ListComponents(ctx, &operatorv1.ListComponentsRequest{Namespace: "default"})
		require.NoError(c, err)
		require.Len(c, resp.GetComponents(), 1)
		assert.Equal(c, password, resolvedPassword(c, resp.GetComponents()[0]))
	}, time.Second*20, time.Millisecond*10)

	// events returns the events of a new component update stream of the app.
	events := func(app operatorv1.OperatorClient) <-chan *operatorv1.ComponentUpdateEvent {
		stream, err := app.ComponentUpdate(ctx, &operatorv1.ComponentUpdateRequest{Namespace: "default"})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, stream.CloseSend()) })
		ch := make(chan *operatorv1.ComponentUpdateEvent, 1000)
		go func() {
			defer close(ch)
			for {
				event, err := stream.Recv()
				if err != nil {
					return
				}
				ch <- event
			}
		}()
		return ch
	}
	myappEvents := events(myapp)
	app1Events := events(app1)

	revision := 1
	apply := func(scopes ...string) {
		revision++
		newcomp := comp.DeepCopy()
		newcomp.ResourceVersion = strconv.Itoa(revision)
		newcomp.Scopes = scopes
		d.components.Set(newcomp)
		d.kubeapi.Informer().Modify(t, newcomp)
	}

	// A stream only delivers the events from after the operator registered
	// it, which the client cannot observe. Apply new revisions until each
	// stream delivers one, to be sure neither misses the scope change.
	for _, ch := range []<-chan *operatorv1.ComponentUpdateEvent{myappEvents, app1Events} {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			apply("myapp", "app1")
			select {
			case event := <-ch:
				require.NotNil(c, event)
				assert.Equal(c, operatorv1.ResourceEventType_UPDATED, event.GetType())
				assert.Equal(c, password, resolvedPassword(c, event.GetComponent()))
			default:
				assert.Fail(c, "no event received yet")
			}
		}, time.Second*20, time.Millisecond*50)
	}

	apply("app1")

	for {
		var event *operatorv1.ComponentUpdateEvent
		select {
		case event = <-myappEvents:
		case <-ctx.Done():
		}
		require.NotNil(t, event, "expected a DELETED event")
		if event.GetType() != operatorv1.ResourceEventType_DELETED {
			continue
		}
		assert.Empty(t, resolvedPassword(t, event.GetComponent()), "DELETED event must not carry the resolved secret")
		assert.NotContains(t, string(event.GetComponent()), base64.StdEncoding.EncodeToString([]byte(password)))
		break
	}
}
