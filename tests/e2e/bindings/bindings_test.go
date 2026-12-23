//go:build e2e
// +build e2e

/*
Copyright 2021 The Dapr Authors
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

package bindings_e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/dapr/dapr/tests/e2e/utils"
	kube "github.com/dapr/dapr/tests/platforms/kubernetes"
	"github.com/dapr/dapr/tests/runner"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiv1 "k8s.io/api/core/v1"
)

type testSendRequest struct {
	Messages []messageData `json:"messages,omitempty"`
}

type messageData struct {
	Data      string `json:"data,omitempty"`
	Operation string `json:"operation"`
}

type receivedTopicsResponse struct {
	ReceivedMessages []string `json:"received_messages,omitempty"`
	FailedMessage    string   `json:"failed_message,omitempty"`
	RoutedMessages   []string `json:"routeed_messages,omitempty"`
}

var testMessages = []string{
	"This message fails",
	"2",
	"3",
	"4",
	"5",
	"6",
	"7",
	"8",
	"9",
	"10",
}

const (
	// Number of times to call the endpoint to check for health.
	numHealthChecks = 60
	// Number of seconds to wait for binding travelling throughout the cluster.
	inputBindingAppName                  = "bindinginput"
	outputBindingAppName                 = "bindingoutput"
	inputBindingGRPCAppName              = "bindinginputgrpc"
	e2eInputBindingImage                 = "e2e-binding_input"
	e2eOutputBindingImage                = "e2e-binding_output"
	e2eInputBindingGRPCImage             = "e2e-binding_input_grpc"
	inputBindingPluggableAppName         = "pluggable-bindinginput"
	outputbindingPluggableAppName        = "pluggable-bindingoutput"
	inputBindingGRPCPluggableAppName     = "pluggable-bindinginputgrpc"
	kafkaBindingsPluggableComponentImage = "e2e-pluggable_kafka-bindings"
	DaprTestTopicEnvVar                  = "DAPR_TEST_TOPIC_NAME"
	DaprTestGRPCTopicEnvVar              = "DAPR_TEST_GRPC_TOPIC_NAME"
	DaprTestInputBindingServiceEnVar     = "DAPR_TEST_INPUT_BINDING_SVC"
	DaprTestCustomPathRouteEnvVar        = "DAPR_TEST_CUSTOM_PATH_ROUTE"
	bindingPropagationDelay              = 10
)

var tr *runner.TestRunner

var bindingsApps []struct {
	suite        string
	inputApp     string
	inputGRPCApp string
	outputApp    string
} = []struct {
	suite        string
	inputApp     string
	inputGRPCApp string
	outputApp    string
}{
	{
		suite:        "built-in",
		inputApp:     inputBindingAppName,
		inputGRPCApp: inputBindingGRPCAppName,
		outputApp:    outputBindingAppName,
	},
}

func TestMain(m *testing.M) {
	utils.SetupLogs("bindings")
	utils.InitHTTPClient(true)

	// These apps will be deployed for hellodapr test before starting actual test
	// and will be cleaned up after all tests are finished automatically
	testApps := []kube.AppDescription{
		{
			AppName:        inputBindingAppName,
			DaprEnabled:    true,
			ImageName:      e2eInputBindingImage,
			Replicas:       1,
			IngressEnabled: true,
			MetricsEnabled: true,
		},
		{
			AppName:        outputBindingAppName,
			DaprEnabled:    true,
			ImageName:      e2eOutputBindingImage,
			Replicas:       1,
			IngressEnabled: true,
			MetricsEnabled: true,
		},
		{
			AppName:        inputBindingGRPCAppName,
			DaprEnabled:    true,
			ImageName:      e2eInputBindingGRPCImage,
			Replicas:       1,
			IngressEnabled: true,
			MetricsEnabled: true,
			AppProtocol:    "grpc",
		},
	}

	if utils.TestTargetOS() != "windows" { // pluggable components feature requires unix socket to work
		pluggableComponents := []apiv1.Container{
			{
				Name:  "kafka-pluggable",
				Image: runner.BuildTestImageName(kafkaBindingsPluggableComponentImage),
			},
		}
		appEnv := map[string]string{
			DaprTestGRPCTopicEnvVar:          "pluggable-test-topic-grpc",
			DaprTestTopicEnvVar:              "pluggable-test-topic",
			DaprTestInputBindingServiceEnVar: "pluggable-bindinginputgrpc",
			DaprTestCustomPathRouteEnvVar:    "pluggable-custom-path",
		}
		testApps = append(testApps, []kube.AppDescription{
			{
				AppName:             inputBindingPluggableAppName,
				DaprEnabled:         true,
				ImageName:           e2eInputBindingImage,
				Replicas:            1,
				IngressEnabled:      true,
				MetricsEnabled:      true,
				PluggableComponents: pluggableComponents,
				AppEnv:              appEnv,
			},
			{
				AppName:             outputbindingPluggableAppName,
				DaprEnabled:         true,
				ImageName:           e2eOutputBindingImage,
				Replicas:            1,
				IngressEnabled:      true,
				MetricsEnabled:      true,
				PluggableComponents: pluggableComponents,
				AppEnv:              appEnv,
			},
			{
				AppName:             inputBindingGRPCPluggableAppName,
				DaprEnabled:         true,
				ImageName:           e2eInputBindingGRPCImage,
				Replicas:            1,
				IngressEnabled:      true,
				MetricsEnabled:      true,
				AppProtocol:         "grpc",
				PluggableComponents: pluggableComponents,
				AppEnv:              appEnv,
			},
		}...)
		bindingsApps = append(bindingsApps, struct {
			suite        string
			inputApp     string
			inputGRPCApp string
			outputApp    string
		}{
			suite:        "pluggable",
			inputApp:     inputBindingPluggableAppName,
			inputGRPCApp: inputBindingGRPCPluggableAppName,
			outputApp:    outputbindingPluggableAppName,
		})
	}

	tr = runner.NewTestRunner("bindings", testApps, nil, nil)
	os.Exit(tr.Start(m))
}

func testBindingsForApp(app struct {
	suite        string
	inputApp     string
	inputGRPCApp string
	outputApp    string
},
) func(t *testing.T) {
	return func(t *testing.T) {
		// setup
		outputExternalURL := tr.Platform.AcquireAppExternalURL(app.outputApp)
		require.NotEmpty(t, outputExternalURL, "bindingoutput external URL must not be empty!")
		inputExternalURL := tr.Platform.AcquireAppExternalURL(app.inputApp)
		require.NotEmpty(t, inputExternalURL, "bindinginput external URL must not be empty!")
		inputGRPCExternalURL := tr.Platform.AcquireAppExternalURL(app.inputGRPCApp)
		require.NotEmpty(t, inputGRPCExternalURL, "bindinginput external URL must not be empty!")
		// This initial probe makes the test wait a little bit longer when needed,
		// making this test less flaky due to delays in the deployment.
		_, err := utils.HTTPGetNTimes(outputExternalURL, numHealthChecks)
		require.NoError(t, err)
		_, err = utils.HTTPGetNTimes(inputExternalURL, numHealthChecks)
		require.NoError(t, err)

		var req testSendRequest
		for _, mes := range testMessages {
			req.Messages = append(req.Messages, messageData{Data: mes, Operation: "create"})
		}
		body, err := json.Marshal(req)
		require.NoError(t, err)

		// act for http
		httpPostWithAssert(t, fmt.Sprintf("%s/tests/send", outputExternalURL), body, http.StatusOK)

		// Poll until all the messages have reached the corresponding input
		// bindings; the sets converge to the asserted state
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			decodedResponse, ok := pollReceivedTopics(c, fmt.Sprintf("%s/tests/get_received_topics", inputExternalURL))
			if !ok {
				return
			}
			// Only the first message fails, all other messages are successfully consumed.
			// nine messages succeed.
			assert.Equal(c, testMessages[1:], decodedResponse.ReceivedMessages)
			// one message fails.
			assert.Equal(c, testMessages[0], decodedResponse.FailedMessage)
			// routed binding will receive all messages
			assert.Equal(c, testMessages[0:], decodedResponse.RoutedMessages)
		}, bindingPropagationDelay*2*time.Second, time.Second, "messages did not reach the input bindings")

		// act for gRPC
		httpPostWithAssert(t, fmt.Sprintf("%s/tests/sendGRPC", outputExternalURL), body, http.StatusOK)

		// Poll until all the messages have reached the corresponding input
		// bindings; the sets converge to the asserted state
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			decodedResponse, ok := pollReceivedTopics(c, fmt.Sprintf("%s/tests/get_received_topics_grpc", outputExternalURL))
			if !ok {
				return
			}
			// Only the first message fails, all other messages are successfully consumed.
			// nine messages succeed.
			assert.Equal(c, testMessages[1:], decodedResponse.ReceivedMessages)
			// one message fails.
			assert.Equal(c, testMessages[0], decodedResponse.FailedMessage)
		}, bindingPropagationDelay*2*time.Second, time.Second, "messages did not reach the input bindings")
	}
}

func TestBindings(t *testing.T) {
	for idx := range bindingsApps {
		app := bindingsApps[idx]
		t.Run(app.suite, testBindingsForApp(app))
	}
}

// pollReceivedTopics reads the received topics for one poll attempt. Failures
// are reported on c, so the poll retries, and each attempt decodes into a fresh
// value, so fields an app omits are never carried over from an earlier read.
func pollReceivedTopics(c *assert.CollectT, url string) (receivedTopicsResponse, bool) {
	var decoded receivedTopicsResponse
	resp, code, err := utils.HTTPPostWithStatus(url, nil)
	if !assert.NoError(c, err) || !assert.Equal(c, http.StatusOK, code) {
		return decoded, false
	}
	return decoded, assert.NoError(c, json.Unmarshal(resp, &decoded))
}

func httpPostWithAssert(t *testing.T, url string, data []byte, status int) []byte {
	// Retry on transient transport errors (e.g. "connection reset by peer"
	// caused by pod restarts or AKS ingress blips). Once we get any HTTP
	// response, surface the status assertion immediately.
	var (
		resp []byte
		code int
	)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		resp, code, err = utils.HTTPPostWithStatus(url, data)
		assert.NoError(c, err, "post %s", url)
	}, 30*time.Second, 1*time.Second, "post %s never returned a response", url)
	require.Equal(t, status, code, "unexpected status posting to %s", url)
	return resp
}
