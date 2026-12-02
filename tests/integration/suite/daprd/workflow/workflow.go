/*
Copyright 2024 The Dapr Authors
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

package workflow

import (
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/accesspolicy"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/activitydispatch"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/admission"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/apphealth"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/attestation"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/basic"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/chaos"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/chaos/activityresult"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/chaos/childnotify"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/chaos/detachedarm"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/chaos/startreassert"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/childnotify"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/continueasnew"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/crossapp"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/dedup"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/detached"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/disk"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/durable"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/executionid"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/externalevent"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/fallback"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/get"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/globalmaxconcurrent"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/healthping"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/hotreload"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/list"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/listener"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/loadbalance"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/maxconcurrent"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/memory"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/nostatestore"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/noworker"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/orderingkey"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/patching"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/payloadsize"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/priority"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/propagation"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/propagation/signed"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/purge"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/purge/force/stale"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/raise/deletetimer"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/reconnect"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/records"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/rerun"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/retries"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/reuseid"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/schedule"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/scheduler"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/scheduler/activityv2"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/scheduler/activityv2/escalationreap"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/scheduler/activityv2/handoff"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/scheduler/fold"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/scheduler/keptinbox"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/scheduler/localwake"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/scheduler/pendingstart"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/scheduler/startdriver"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/scheduler/wakev2"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/security"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/selecttask"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/signing"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/stagedops"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/starttime"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/statefulhistory"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/statestore"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/taskexecutionid"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/terminate"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/terminate/batched"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/timer"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/tracing"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/unstartable"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/upgrade"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/workflow/versioning"
)
