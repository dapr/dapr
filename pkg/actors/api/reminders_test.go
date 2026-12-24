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

package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	commonv1 "github.com/dapr/dapr/pkg/proto/common/v1"
)

func TestCreateReminderRequestFailurePolicyJSON(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		body   string
		expFP  *commonv1.JobFailurePolicy
		expErr bool
	}{
		"no failure policy": {
			body: `{"dueTime":"1s"}`,
		},
		"null failure policy": {
			body: `{"dueTime":"1s","failure_policy":null}`,
		},
		"constant": {
			body: `{"dueTime":"1s","failure_policy":{"constant":{"interval":"30s","maxRetries":100}}}`,
			expFP: &commonv1.JobFailurePolicy{
				Policy: &commonv1.JobFailurePolicy_Constant{
					Constant: &commonv1.JobFailurePolicyConstant{
						Interval:   durationpb.New(30 * time.Second),
						MaxRetries: new(uint32(100)),
					},
				},
			},
		},
		"drop": {
			body: `{"dueTime":"1s","failure_policy":{"drop":{}}}`,
			expFP: &commonv1.JobFailurePolicy{
				Policy: &commonv1.JobFailurePolicy_Drop{
					Drop: new(commonv1.JobFailurePolicyDrop),
				},
			},
		},
		"invalid failure policy": {
			body:   `{"dueTime":"1s","failure_policy":{"constant":{"interval":"foo"}}}`,
			expErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var req CreateReminderRequest
			err := json.Unmarshal([]byte(test.body), &req)
			if test.expErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "1s", req.DueTime)
			require.Truef(t, proto.Equal(test.expFP, req.FailurePolicy), "expected %v, got %v", test.expFP, req.FailurePolicy)
		})
	}
}
