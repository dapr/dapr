/*
Copyright 2025 The Dapr Authors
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

package common

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/dapr/dapr/pkg/actors/reserved"
	"github.com/dapr/durabletask-go/api/protos"
)

type ActorTypeBuilder struct {
	ns string
}

func NewActorTypeBuilder(namespace string) *ActorTypeBuilder {
	return &ActorTypeBuilder{
		ns: namespace,
	}
}

func (a *ActorTypeBuilder) Workflow(appID string) string {
	return "dapr.internal." + a.ns + "." + appID + ".workflow"
}

func (a *ActorTypeBuilder) Activity(appID string) string {
	return "dapr.internal." + a.ns + "." + appID + ".activity"
}

// ReservedNamePrefix is the prefix of the names of the workflows and
// activities daprd implements itself.
const ReservedNamePrefix = "dapr.internal."

// ParsableTraceContext returns tc, or nil if the workflow engine cannot parse
// it. The engine's parser indexes the decoded trace flags of a four part
// traceparent without checking that there are any, and it runs outside the
// engine's panic recovery, so a traceparent ending in "-" stops the process
// each time the event carrying it is loaded.
func ParsableTraceContext(tc *protos.TraceContext) *protos.TraceContext {
	if parts := strings.Split(tc.GetTraceParent(), "-"); len(parts) == 4 && parts[3] == "" {
		return nil
	}
	return tc
}
