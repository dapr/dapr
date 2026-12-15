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

package standalone

import (
	"context"
	"testing"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(jwtemptyaudience))
}

// jwtemptyaudience tests that daprd still gets its identity when the JWT
// audience list has an empty entry, such as from a trailing comma.
type jwtemptyaudience struct {
	daprd  *daprd.Daprd
	sentry *sentry.Sentry
}

func (j *jwtemptyaudience) Setup(t *testing.T) []framework.Option {
	j.sentry = sentry.New(t,
		sentry.WithMode("standalone"),
		sentry.WithEnableJWT(true),
	)

	j.daprd = daprd.New(t,
		daprd.WithAppID("standalone-app"),
		daprd.WithMode("standalone"),
		daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_TRUST_ANCHORS", string(j.sentry.CABundle().X509.TrustAnchors))),
		daprd.WithSentryAddress(j.sentry.Address()),
		daprd.WithEnableMTLS(true),
		daprd.WithNamespace("default"),
		daprd.WithSentryRequestJwtAudiences("my-audience", ""),
	)

	return []framework.Option{
		framework.WithProcesses(j.sentry, j.daprd),
	}
}

func (j *jwtemptyaudience) Run(t *testing.T, ctx context.Context) {
	j.sentry.WaitUntilRunning(t, ctx)
	j.daprd.WaitUntilRunning(t, ctx)
}
