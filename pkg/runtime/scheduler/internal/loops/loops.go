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

package loops

import (
	"context"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
)

type hostbase struct{}

func (*hostbase) isEventHost() {}

type EventHost interface{ isEventHost() }

type connbase struct{}

func (*connbase) isEventConn() {}

type EventConn interface{ isEventConn() }

type ReloadClients struct {
	*hostbase
	Addresses []string
	// SupportsPullGrants is true when every scheduler host advertises
	// Host.supports_pull_grants.
	SupportsPullGrants bool
}

type Connect struct {
	*connbase
	Clients    []schedulerv1pb.SchedulerClient
	CloseConns []context.CancelFunc
	// Addresses holds the scheduler address of each client.
	Addresses          []string
	SupportsPullGrants bool
}

type Disconnect struct {
	*connbase
}

type Reconnect struct {
	*connbase
	AppTarget  *bool
	ActorTypes *[]string
}

type Close struct {
	*connbase
	*hostbase
}
