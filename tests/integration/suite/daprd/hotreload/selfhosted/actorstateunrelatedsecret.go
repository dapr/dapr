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

package selfhosted

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(actorstateunrelatedsecret))
}

// actorstateunrelatedsecret ensures that, while an actor state store is
// loaded, hot reload installs a state store whose actorStateStore secret
// resolves to false when the read of another secret of the store fails.
type actorstateunrelatedsecret struct {
	daprd  *daprd.Daprd
	resDir string
}

func (a *actorstateunrelatedsecret) Setup(t *testing.T) []framework.Option {
	place := placement.New(t)

	secretsFile := filepath.Join(t.TempDir(), "secrets.json")
	require.NoError(t, os.WriteFile(secretsFile, []byte(`{"actorflag": "false"}`), 0o600))

	a.resDir = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(a.resDir, "state.yaml"), []byte(actorStateStoreComp), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(a.resDir, "secret.yaml"), fmt.Appendf(nil, `
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
 name: mysecretstore
spec:
 type: secretstores.local.file
 version: v1
 metadata:
 - name: secretsFile
   value: '%s'
`, secretsFile), 0o600))

	a.daprd = daprd.New(t,
		daprd.WithResourcesDir(a.resDir),
		daprd.WithPlacementAddresses(place.Address()),
	)

	return []framework.Option{
		framework.WithProcesses(place, a.daprd),
	}
}

func (a *actorstateunrelatedsecret) Run(t *testing.T, ctx context.Context) {
	a.daprd.WaitUntilRunning(t, ctx)

	// password comes before actorStateStore, so it is the index of the failed
	// read, not the order of the errors, that decides.
	require.NoError(t, os.WriteFile(filepath.Join(a.resDir, "otherstore.yaml"), []byte(`
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
 name: otherstore
spec:
 type: state.in-memory
 version: v1
 metadata:
 - name: password
   secretKeyRef:
     name: missing
     key: missing
 - name: actorStateStore
   secretKeyRef:
     name: actorflag
     key: actorflag
auth:
 secretStore: mysecretstore
`), 0o600))

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		comps := a.daprd.GetMetaRegisteredComponents(c, ctx)
		names := make([]string, 0, len(comps))
		for _, comp := range comps {
			names = append(names, comp.GetName())
		}
		assert.Contains(c, names, "otherstore")
	}, time.Second*20, time.Millisecond*10)

	resp, err := a.daprd.GRPCClient(t, ctx).GetMetadata(ctx, new(rtv1.GetMetadataRequest))
	require.NoError(t, err)
	assert.Equal(t, rtv1.ActorRuntime_RUNNING, resp.GetActorRuntime().GetRuntimeStatus())
}
