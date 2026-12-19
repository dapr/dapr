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

package conversation

import (
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/conversation/alpha1"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/conversation/alpha2"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/conversation/anthropic"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/conversation/federation"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/conversation/headers"
	_ "github.com/dapr/dapr/tests/integration/suite/daprd/conversation/reasoning"
)
