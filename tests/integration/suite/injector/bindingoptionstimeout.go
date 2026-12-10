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

package injector

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/dapr/dapr/tests/integration/framework"
	procinjector "github.com/dapr/dapr/tests/integration/framework/process/injector"
	procsentry "github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(bindingoptionstimeout))
}

// bindingoptionstimeout verifies the injector turns the
// dapr.io/app-binding-options-timeout annotation into the matching daprd flag,
// and passes no flag at all when the annotation is absent.
type bindingoptionstimeout struct {
	injector *procinjector.Injector
}

func (b *bindingoptionstimeout) Setup(t *testing.T) []framework.Option {
	sentry := procsentry.New(t,
		procsentry.WithTrustDomain("integration.test.dapr.io"),
		procsentry.WithNamespace("dapr-system"),
	)
	b.injector = procinjector.New(t,
		procinjector.WithNamespace("dapr-system"),
		procinjector.WithSentry(sentry),
	)
	return []framework.Option{
		framework.WithProcesses(sentry, b.injector),
	}
}

func (b *bindingoptionstimeout) Run(t *testing.T, ctx context.Context) {
	b.injector.WaitUntilRunning(t, ctx)

	t.Run("annotation set", func(t *testing.T) {
		args := b.daprdArgs(t, ctx, map[string]string{
			"dapr.io/enabled":                     "true",
			"dapr.io/app-id":                      "dapr-app",
			"dapr.io/app-binding-options-timeout": "30s",
		})
		assert.Contains(t, strings.Join(args, " "), "--app-binding-options-timeout 30s")
	})

	t.Run("annotation absent", func(t *testing.T) {
		args := b.daprdArgs(t, ctx, map[string]string{
			"dapr.io/enabled": "true",
			"dapr.io/app-id":  "dapr-app",
		})
		assert.NotContains(t, strings.Join(args, " "), "--app-binding-options-timeout")
	})
}

// daprdArgs runs the pod through the injector and returns the args of the
// injected daprd container.
func (b *bindingoptionstimeout) daprdArgs(t *testing.T, ctx context.Context, annotations map[string]string) []string {
	t.Helper()

	return injectDaprd(t, ctx, b.injector, annotations).Args
}
