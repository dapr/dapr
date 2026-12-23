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

package config

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opencensus.io/stats/view"
	"google.golang.org/grpc"
	"gopkg.in/yaml.v3"

	configapi "github.com/dapr/dapr/pkg/apis/configuration/v1alpha1"
	"github.com/dapr/dapr/pkg/buildinfo"
	env "github.com/dapr/dapr/pkg/config/env"
	operatorv1pb "github.com/dapr/dapr/pkg/proto/operator/v1"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/kit/logger"
)

func TestLoadStandaloneConfiguration(t *testing.T) {
	testCases := []struct {
		name          string
		path          string
		errorExpected bool
	}{
		{
			name:          "Valid config file",
			path:          "./testdata/config.yaml",
			errorExpected: false,
		},
		{
			name:          "Invalid file path",
			path:          "invalid_file.yaml",
			errorExpected: true,
		},
		{
			name:          "Invalid config file",
			path:          "./testdata/invalid_secrets_config.yaml",
			errorExpected: true,
		},
		{
			name:          "Valid actor state stores config",
			path:          "./testdata/actor_state_stores_config.yaml",
			errorExpected: false,
		},
		{
			name:          "Invalid actor state stores config",
			path:          "./testdata/invalid_actor_state_stores_config.yaml",
			errorExpected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			config, err := LoadStandaloneConfiguration(tc.path)
			if tc.errorExpected {
				require.Error(t, err, "Expected an error")
				assert.Nil(t, config, "Config should not be loaded")
			} else {
				require.NoError(t, err, "Unexpected error")
				assert.NotNil(t, config, "Config not loaded as expected")
			}
		})
	}

	t.Run("parse environment variables", func(t *testing.T) {
		t.Setenv("DAPR_SECRET", "keepitsecret")
		config, err := LoadStandaloneConfiguration("./testdata/env_variables_config.yaml")
		require.NoError(t, err, "Unexpected error")
		assert.NotNil(t, config, "Config not loaded as expected")
		assert.Equal(t, "keepitsecret", config.Spec.Secrets.Scopes[0].AllowedSecrets[0])
	})

	t.Run("check Kind and Name", func(t *testing.T) {
		config, err := LoadStandaloneConfiguration("./testdata/config.yaml")
		require.NoError(t, err, "Unexpected error")
		assert.NotNil(t, config, "Config not loaded as expected")
		assert.Equal(t, "secretappconfig", config.Name)
		assert.Equal(t, "Configuration", config.Kind)
	})

	t.Run("metrics spec", func(t *testing.T) {
		testCases := []struct {
			name                    string
			confFile                string
			metricEnabled           bool
			recordErrorCodesEnabled bool
		}{
			{
				name:          "metric is enabled by default",
				confFile:      "./testdata/config.yaml",
				metricEnabled: true,
			},
			{
				name:                    "recordErrorCodes is enabled by config",
				confFile:                "./testdata/metric_rec.yaml",
				metricEnabled:           true,
				recordErrorCodesEnabled: true,
			},
			{
				name:          "metric is disabled by config",
				confFile:      "./testdata/metric_disabled.yaml",
				metricEnabled: false,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				config, err := LoadStandaloneConfiguration(tc.confFile)
				require.NoError(t, err)
				assert.Equal(t, tc.metricEnabled, config.Spec.MetricSpec.GetEnabled())
				assert.Equal(t, tc.recordErrorCodesEnabled, config.Spec.MetricSpec.GetRecordErrorCodes())
			})
		}
	})

	t.Run("components spec", func(t *testing.T) {
		testCases := []struct {
			name           string
			confFile       string
			componentsDeny []string
		}{
			{
				name:           "component deny list",
				confFile:       "./testdata/components_config.yaml",
				componentsDeny: []string{"foo.bar", "hello.world/v1"},
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				config, err := LoadStandaloneConfiguration(tc.confFile)
				require.NoError(t, err)
				assert.True(t, reflect.DeepEqual(tc.componentsDeny, config.Spec.ComponentsSpec.Deny))
			})
		}
	})

	t.Run("features spec", func(t *testing.T) {
		testCases := []struct {
			name           string
			confFile       string
			featureName    Feature
			featureEnabled bool
		}{
			{
				name:           "feature is enabled",
				confFile:       "./testdata/feature_config.yaml",
				featureName:    Feature("Actor.Reentrancy"),
				featureEnabled: true,
			},
			{
				name:           "feature is disabled",
				confFile:       "./testdata/feature_config.yaml",
				featureName:    Feature("Test.Feature"),
				featureEnabled: false,
			},
			{
				name:           "feature is disabled if missing",
				confFile:       "./testdata/feature_config.yaml",
				featureName:    Feature("Test.Missing"),
				featureEnabled: false,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				config, err := LoadStandaloneConfiguration(tc.confFile)
				require.NoError(t, err)
				config.LoadFeatures()
				assert.Equal(t, tc.featureEnabled, config.IsFeatureEnabled(tc.featureName))
			})
		}
	})

	t.Run("mTLS spec", func(t *testing.T) {
		config, err := LoadStandaloneConfiguration("./testdata/mtls_config.yaml")
		require.NoError(t, err)
		mtlsSpec := config.GetMTLSSpec()
		assert.True(t, mtlsSpec.Enabled)
		assert.Equal(t, "25s", mtlsSpec.WorkloadCertTTL)
		assert.Equal(t, "1h", mtlsSpec.AllowedClockSkew)
	})

	t.Run("multiple configurations", func(t *testing.T) {
		config, err := LoadStandaloneConfiguration("./testdata/feature_config.yaml", "./testdata/mtls_config.yaml")
		require.NoError(t, err)

		// From feature_config.yaml
		config.LoadFeatures()
		assert.True(t, config.IsFeatureEnabled("Actor.Reentrancy"))
		assert.False(t, config.IsFeatureEnabled("Test.Feature"))

		// From mtls_config.yaml
		mtlsSpec := config.GetMTLSSpec()
		assert.True(t, mtlsSpec.Enabled)
		assert.Equal(t, "25s", mtlsSpec.WorkloadCertTTL)
		assert.Equal(t, "1h", mtlsSpec.AllowedClockSkew)
	})

	t.Run("multiple configurations with overriding", func(t *testing.T) {
		config, err := LoadStandaloneConfiguration("./testdata/feature_config.yaml", "./testdata/mtls_config.yaml", "./testdata/override.yaml")
		require.NoError(t, err)

		// From feature_config.yaml
		// Should both be overridden
		config.LoadFeatures()
		assert.False(t, config.IsFeatureEnabled("Actor.Reentrancy"))
		assert.True(t, config.IsFeatureEnabled("Test.Feature"))

		// From mtls_config.yaml
		mtlsSpec := config.GetMTLSSpec()
		assert.False(t, mtlsSpec.Enabled) // Overridden
		assert.Equal(t, "25s", mtlsSpec.WorkloadCertTTL)
		assert.Equal(t, "1h", mtlsSpec.AllowedClockSkew)
	})

	// Unlike other lists, actor state store bindings from several files add
	// up: a later file must not drop the bindings of an earlier one, and the
	// validation sees the bindings of every file together.
	t.Run("multiple configurations with actor state store bindings", func(t *testing.T) {
		writeConfig := func(t *testing.T, actors string) string {
			t.Helper()
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(`
apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: config
spec:
`+actors), 0o600))
			return path
		}
		transactions := writeConfig(t, `
  actors:
    stateStores:
      - name: wallet-transactions
        actorTypes: ["TransactionActor"]
`)
		balance := writeConfig(t, `
  actors:
    stateStores:
      - name: wallet-balance
        actorTypes: ["BalanceActor"]
`)
		conflicting := writeConfig(t, `
  actors:
    stateStores:
      - name: wallet-balance
        actorTypes: ["TransactionActor"]
`)
		noActors := writeConfig(t, `
  features:
    - name: Actor.Reentrancy
      enabled: true
`)
		nullActors := writeConfig(t, `
  actors:
`)

		t.Run("bindings from every file are kept", func(t *testing.T) {
			config, err := LoadStandaloneConfiguration(transactions, balance, noActors, nullActors)
			require.NoError(t, err)
			assert.Equal(t, map[string]string{
				"TransactionActor": "wallet-transactions",
				"BalanceActor":     "wallet-balance",
			}, config.Spec.ActorsSpec.StateStoreByActorType())
		})

		t.Run("an actor type bound in two files is rejected", func(t *testing.T) {
			_, err := LoadStandaloneConfiguration(transactions, conflicting, nullActors)
			require.ErrorContains(t, err, `actor type "TransactionActor" is bound to more than one state store: "wallet-transactions" and "wallet-balance"`)
		})
	})

	t.Run("tracing spec headers and timeout", func(t *testing.T) {
		config, err := LoadStandaloneConfiguration("./testdata/tracing_config.yaml")
		require.NoError(t, err)
		require.Len(t, config.Spec.TracingSpec.Otel.Headers, 2)
		assert.Equal(t, "header1=value1", config.Spec.TracingSpec.Otel.Headers[0])
		assert.Equal(t, "header2=value2", config.Spec.TracingSpec.Otel.Headers[1])
		require.NotNil(t, config.Spec.TracingSpec.Otel.Timeout)
		assert.Equal(t, 5*time.Second, *config.Spec.TracingSpec.Otel.Timeout)
	})

	t.Run("tracing invalid spec", func(t *testing.T) {
		_, err := LoadStandaloneConfiguration("./testdata/tracing_invalid_config.yaml")
		require.Error(t, err)
	})
}

func TestSortAndValidateSecretsConfigration(t *testing.T) {
	testCases := []struct {
		name          string
		config        Configuration
		errorExpected bool
	}{
		{
			name:          "empty configuration",
			errorExpected: false,
		},
		{
			name: "incorrect default access",
			config: Configuration{
				Spec: ConfigurationSpec{
					Secrets: &SecretsSpec{
						Scopes: []SecretsScope{
							{
								StoreName:     "testStore",
								DefaultAccess: "incorrect",
							},
						},
					},
				},
			},
			errorExpected: true,
		},
		{
			name: "empty default access",
			config: Configuration{
				Spec: ConfigurationSpec{
					Secrets: &SecretsSpec{
						Scopes: []SecretsScope{
							{
								StoreName: "testStore",
							},
						},
					},
				},
			},
			errorExpected: false,
		},
		{
			name: "repeated store Name",
			config: Configuration{
				Spec: ConfigurationSpec{
					Secrets: &SecretsSpec{
						Scopes: []SecretsScope{
							{
								StoreName:     "testStore",
								DefaultAccess: AllowAccess,
							},
							{
								StoreName:     "testStore",
								DefaultAccess: DenyAccess,
							},
						},
					},
				},
			},
			errorExpected: true,
		},
		{
			name: "simple secrets config",
			config: Configuration{
				Spec: ConfigurationSpec{
					Secrets: &SecretsSpec{
						Scopes: []SecretsScope{
							{
								StoreName:      "testStore",
								DefaultAccess:  DenyAccess,
								AllowedSecrets: []string{"Z", "b", "a", "c"},
							},
						},
					},
				},
			},
			errorExpected: false,
		},
		{
			name: "case-insensitive default access",
			config: Configuration{
				Spec: ConfigurationSpec{
					Secrets: &SecretsSpec{
						Scopes: []SecretsScope{
							{
								StoreName:      "testStore",
								DefaultAccess:  "DeNY",
								AllowedSecrets: []string{"Z", "b", "a", "c"},
							},
						},
					},
				},
			},
			errorExpected: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.config.sortAndValidateSecretsConfiguration()
			if tc.errorExpected {
				require.Error(t, err, "expected validation to fail")
			} else if tc.config.Spec.Secrets != nil {
				for _, scope := range tc.config.Spec.Secrets.Scopes {
					assert.True(t, slices.IsSorted(scope.AllowedSecrets), "expected sorted slice")
					assert.True(t, slices.IsSorted(scope.DeniedSecrets), "expected sorted slice")
				}
			}
		})
	}
}

func TestIsSecretAllowed(t *testing.T) {
	testCases := []struct {
		name           string
		scope          SecretsScope
		secretKey      string
		expectedResult bool
	}{
		{
			name:           "Empty scope default allow all",
			secretKey:      "random",
			expectedResult: true,
		},
		{
			name:           "Empty scope default allow all empty key",
			expectedResult: true,
		},
		{
			name: "default deny all secrets empty key",
			scope: SecretsScope{
				StoreName:     "testName",
				DefaultAccess: "DeNy", // check case-insensitivity
			},
			secretKey:      "",
			expectedResult: false,
		},
		{
			name: "default allow all secrets empty key",
			scope: SecretsScope{
				StoreName:     "testName",
				DefaultAccess: "AllOw", // check case-insensitivity
			},
			secretKey:      "",
			expectedResult: true,
		},
		{
			name: "default deny all secrets",
			scope: SecretsScope{
				StoreName:     "testName",
				DefaultAccess: DenyAccess,
			},
			secretKey:      "random",
			expectedResult: false,
		},
		{
			name: "default deny with specific allow secrets",
			scope: SecretsScope{
				StoreName:      "testName",
				DefaultAccess:  DenyAccess,
				AllowedSecrets: []string{"key1"},
			},
			secretKey:      "key1",
			expectedResult: true,
		},
		{
			name: "default allow with specific allow secrets",
			scope: SecretsScope{
				StoreName:      "testName",
				DefaultAccess:  AllowAccess,
				AllowedSecrets: []string{"key1"},
			},
			secretKey:      "key2",
			expectedResult: false,
		},
		{
			name: "default allow with specific deny secrets",
			scope: SecretsScope{
				StoreName:     "testName",
				DefaultAccess: AllowAccess,
				DeniedSecrets: []string{"key1"},
			},
			secretKey:      "key1",
			expectedResult: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expectedResult, tc.scope.IsSecretAllowed(tc.secretKey), "incorrect access")
		})
	}
}

func TestContainsKey(t *testing.T) {
	s := []string{"a", "b", "c", "z"}
	assert.False(t, containsKey(s, "h"), "unexpected result")
	assert.True(t, containsKey(s, "b"), "unexpected result")
}

func TestFeatureEnabled(t *testing.T) {
	config := Configuration{
		Spec: ConfigurationSpec{
			Features: []FeatureSpec{
				{
					Name:    "testEnabled",
					Enabled: true,
				},
				{
					Name:    "testDisabled",
					Enabled: false,
				},
			},
		},
	}
	config.LoadFeatures()

	assert.True(t, config.IsFeatureEnabled("testEnabled"))
	assert.False(t, config.IsFeatureEnabled("testDisabled"))
	assert.False(t, config.IsFeatureEnabled("testMissing"))

	// Test config.EnabledFeatures
	// We sort the values before comparing because order isn't guaranteed (and doesn't matter)
	actual := config.EnabledFeatures()
	expect := append([]string{"testEnabled"}, buildinfo.Features()...)
	slices.Sort(actual)
	slices.Sort(expect)
	assert.Equal(t, actual, expect)
}

func TestSetTracingSpecFromEnv(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otlpendpoint:1234")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "api-key1=value1,api-key2=value2")

	// get default configuration
	conf := LoadDefaultConfiguration()

	// set tracing spec from env
	err := SetTracingSpecFromEnv(conf)
	require.NoError(t, err)

	assert.Equal(t, "otlpendpoint:1234", conf.Spec.TracingSpec.Otel.EndpointAddress)
	assert.Equal(t, "http", conf.Spec.TracingSpec.Otel.Protocol)
	require.False(t, conf.Spec.TracingSpec.Otel.GetIsSecure())
	require.Len(t, conf.Spec.TracingSpec.Otel.Headers, 2)
	assert.Contains(t, conf.Spec.TracingSpec.Otel.Headers, "api-key1=value1")
	assert.Contains(t, conf.Spec.TracingSpec.Otel.Headers, "api-key2=value2")

	// Spec from config file should not be overridden
	conf = LoadDefaultConfiguration()
	conf.Spec.TracingSpec.Otel.EndpointAddress = "configfileendpoint:4321"
	conf.Spec.TracingSpec.Otel.Protocol = "grpc"
	conf.Spec.TracingSpec.Otel.IsSecure = new(true)
	conf.Spec.TracingSpec.Otel.Headers = []string{"another-key1=value1"}

	// set tracing spec from env
	err = SetTracingSpecFromEnv(conf)
	require.NoError(t, err)

	assert.Equal(t, "configfileendpoint:4321", conf.Spec.TracingSpec.Otel.EndpointAddress)
	assert.Equal(t, "grpc", conf.Spec.TracingSpec.Otel.Protocol)
	require.True(t, conf.Spec.TracingSpec.Otel.GetIsSecure())
	require.Len(t, conf.Spec.TracingSpec.Otel.Headers, 1)
	assert.Equal(t, "another-key1=value1", conf.Spec.TracingSpec.Otel.Headers[0])
}

func TestTracingPrecedenceFromEnv(t *testing.T) {
	t.Setenv(env.OtlpExporterTracesEndpoint, "tracesendpoint:4321")
	t.Setenv(env.OtlpExporterEndpoint, "configfileendpoint:4321")
	t.Setenv(env.OtlpExporterTracesProtocol, "grpc")
	t.Setenv(env.OtlpExporterProtocol, "http")
	t.Setenv(env.OtlpExporterTracesHeaders, "traces-key1=value1,traces-key2=value2")
	t.Setenv(env.OtlpExporterHeaders, "key1=value1,key2=value2")
	t.Setenv(env.OtlpExporterTracesTimeout, "2000")
	t.Setenv(env.OtlpExporterTimeout, "1000")

	conf := LoadDefaultConfiguration()
	err := SetTracingSpecFromEnv(conf)
	require.NoError(t, err)

	assert.Equal(t, "tracesendpoint:4321", conf.Spec.TracingSpec.Otel.EndpointAddress)
	assert.Equal(t, "grpc", conf.Spec.TracingSpec.Otel.Protocol)
	require.Len(t, conf.Spec.TracingSpec.Otel.Headers, 2)
	assert.Contains(t, conf.Spec.TracingSpec.Otel.Headers, "traces-key1=value1")
	assert.Contains(t, conf.Spec.TracingSpec.Otel.Headers, "traces-key2=value2")
	require.NotNil(t, conf.Spec.TracingSpec.Otel.Timeout)
	assert.Equal(t, 2*time.Second, *conf.Spec.TracingSpec.Otel.Timeout)
}

func TestTracingConfigHeadersPrecedenceOverEnv(t *testing.T) {
	// When endpointAddress is already set in config, SetTracingSpecFromEnv
	// returns early and env var headers/timeout are not applied
	t.Setenv(env.OtlpExporterTracesHeaders, "env-key=env-value")
	t.Setenv(env.OtlpExporterTracesTimeout, "5000")

	conf := &Configuration{
		Spec: ConfigurationSpec{
			TracingSpec: &TracingSpec{
				Otel: &OtelSpec{
					EndpointAddress: "already-set:4317",
					Protocol:        "grpc",
					Headers:         []string{"config-key=config-value"},
				},
			},
		},
	}

	err := SetTracingSpecFromEnv(conf)
	require.NoError(t, err)

	// Config headers should be unchanged; env var headers should NOT be appended
	require.Len(t, conf.Spec.TracingSpec.Otel.Headers, 1)
	assert.Equal(t, "config-key=config-value", conf.Spec.TracingSpec.Otel.Headers[0])

	// Timeout should remain nil since env vars were not applied
	assert.Nil(t, conf.Spec.TracingSpec.Otel.Timeout)
}

func TestTracingTimeoutFromEnv(t *testing.T) {
	t.Setenv(env.OtlpExporterTracesTimeout, "invalid")
	conf := LoadDefaultConfiguration()
	err := SetTracingSpecFromEnv(conf)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid syntax")
	assert.Nil(t, conf.Spec.TracingSpec.Otel.Timeout)

	t.Setenv(env.OtlpExporterTracesTimeout, "-1")
	conf = LoadDefaultConfiguration()
	err = SetTracingSpecFromEnv(conf)
	require.NoError(t, err)
	assert.Nil(t, conf.Spec.TracingSpec.Otel.Timeout)
}

func TestAPIAccessRules(t *testing.T) {
	config := &Configuration{
		Spec: ConfigurationSpec{
			APISpec: &APISpec{
				Allowed: APIAccessRules{
					APIAccessRule{Name: "foo", Version: "v1", Protocol: "http"},
					APIAccessRule{Name: "MyMethod", Version: "v1alpha1", Protocol: "grpc"},
				},
				Denied: APIAccessRules{
					APIAccessRule{Name: "bar", Version: "v1", Protocol: "http"},
				},
			},
		},
	}

	apiSpec := config.Spec.APISpec

	assert.Equal(t, []string{"v1/foo"}, slices.Collect(maps.Keys(apiSpec.Allowed.GetRulesByProtocol(APIAccessRuleProtocolHTTP))))
	assert.Equal(t, []string{"v1alpha1/MyMethod"}, slices.Collect(maps.Keys(apiSpec.Allowed.GetRulesByProtocol(APIAccessRuleProtocolGRPC))))
	assert.Equal(t, []string{"v1/bar"}, slices.Collect(maps.Keys(apiSpec.Denied.GetRulesByProtocol(APIAccessRuleProtocolHTTP))))
	assert.Empty(t, slices.Collect(maps.Keys(apiSpec.Denied.GetRulesByProtocol(APIAccessRuleProtocolGRPC))))
}

func TestSortMetrics(t *testing.T) {
	t.Run("metrics overrides metric - enabled false", func(t *testing.T) {
		config := &Configuration{
			Spec: ConfigurationSpec{
				MetricSpec: &MetricSpec{
					Enabled: new(true),
					Rules: []MetricsRule{
						{
							Name: "rule",
						},
					},
				},
				MetricsSpec: &MetricSpec{
					Enabled: new(false),
				},
			},
		}

		config.sortMetricsSpec()
		assert.False(t, config.Spec.MetricSpec.GetEnabled())
		assert.Equal(t, "rule", config.Spec.MetricSpec.Rules[0].Name)
	})

	t.Run("metrics overrides metric - enabled true", func(t *testing.T) {
		config := &Configuration{
			Spec: ConfigurationSpec{
				MetricSpec: &MetricSpec{
					Enabled: new(false),
					Rules: []MetricsRule{
						{
							Name: "rule",
						},
					},
				},
				MetricsSpec: &MetricSpec{
					Enabled: new(true),
				},
			},
		}

		config.sortMetricsSpec()
		assert.True(t, config.Spec.MetricSpec.GetEnabled())
		assert.Equal(t, "rule", config.Spec.MetricSpec.Rules[0].Name)
	})

	t.Run("nil metrics enabled doesn't overrides", func(t *testing.T) {
		config := &Configuration{
			Spec: ConfigurationSpec{
				MetricSpec: &MetricSpec{
					Enabled: new(true),
					Rules: []MetricsRule{
						{
							Name: "rule",
						},
					},
				},
				MetricsSpec: &MetricSpec{},
			},
		}

		config.sortMetricsSpec()
		assert.True(t, config.Spec.MetricSpec.GetEnabled())
		assert.Equal(t, "rule", config.Spec.MetricSpec.Rules[0].Name)
	})

	t.Run("metrics overrides metric - workflow", func(t *testing.T) {
		config := &Configuration{
			Spec: ConfigurationSpec{
				MetricSpec: &MetricSpec{},
				MetricsSpec: &MetricSpec{
					Workflow: &WorkflowMetrics{
						LatencyDistributionBuckets: new([]int{10, 20, 30}),
					},
				},
			},
		}

		config.sortMetricsSpec()
		require.NotNil(t, config.Spec.MetricSpec.Workflow)
		require.NotNil(t, config.Spec.MetricSpec.Workflow.LatencyDistributionBuckets)
		assert.Equal(t, []int{10, 20, 30}, *config.Spec.MetricSpec.Workflow.LatencyDistributionBuckets)
	})
}

func TestMetricsGetHTTPIncreasedCardinality(t *testing.T) {
	log := logger.NewLogger("test")
	log.SetOutput(io.Discard)

	t.Run("no http configuration, returns true", func(t *testing.T) {
		m := MetricSpec{
			HTTP: nil,
		}
		assert.True(t, m.GetHTTPIncreasedCardinality(log))
	})

	t.Run("nil value, returns true", func(t *testing.T) {
		m := MetricSpec{
			HTTP: &MetricHTTP{
				IncreasedCardinality: nil,
			},
		}
		assert.True(t, m.GetHTTPIncreasedCardinality(log))
	})

	t.Run("value is set to true", func(t *testing.T) {
		m := MetricSpec{
			HTTP: &MetricHTTP{
				IncreasedCardinality: new(true),
			},
		}
		assert.True(t, m.GetHTTPIncreasedCardinality(log))
	})

	t.Run("value is set to false", func(t *testing.T) {
		m := MetricSpec{
			HTTP: &MetricHTTP{
				IncreasedCardinality: new(false),
			},
		}
		assert.False(t, m.GetHTTPIncreasedCardinality(log))
	})
}

func TestMetricsGetHTTPLatencyDistributionBuckets(t *testing.T) {
	log := logger.NewLogger("test")
	log.SetOutput(io.Discard)

	defaultLatencyDistribution := []float64{1, 2, 3, 4, 5, 6, 8, 10, 13, 16, 20, 25, 30, 40, 50, 65, 80, 100, 130, 160, 200, 250, 300, 400, 500, 650, 800, 1_000, 2_000, 5_000, 10_000, 20_000, 50_000, 100_000}
	latencyDistribution := view.Distribution(defaultLatencyDistribution...)
	t.Run("no http configuration, returns default latency distribution buckets", func(t *testing.T) {
		m := MetricSpec{
			HTTP: nil,
		}
		assert.Equal(t, latencyDistribution.Buckets, m.GetLatencyDistribution(log).Buckets)
	})

	t.Run("nil value, returns latency distribution buckets", func(t *testing.T) {
		m := MetricSpec{
			LatencyDistributionBuckets: nil,
		}
		assert.Equal(t, latencyDistribution.Buckets, m.GetLatencyDistribution(log).Buckets)
	})

	customLatencyDistribution := []float64{1, 2, 3}
	latencyDistribution = view.Distribution(customLatencyDistribution...)
	t.Run("value is set to list of integers", func(t *testing.T) {
		m := MetricSpec{
			LatencyDistributionBuckets: new([]int{1, 2, 3}),
		}
		assert.Equal(t, latencyDistribution.Buckets, m.GetLatencyDistribution(log).Buckets)
	})
}

func TestMetricsGetWorkflowLatencyDistribution(t *testing.T) {
	log := logger.NewLogger("test")
	log.SetOutput(io.Discard)

	sharedDistribution := view.Distribution([]float64{1, 2, 3, 4, 5}...)

	t.Run("nil workflow spec falls back to the shared distribution", func(t *testing.T) {
		m := MetricSpec{
			Workflow: nil,
		}
		assert.Same(t, sharedDistribution, m.GetWorkflowLatencyDistribution(log, sharedDistribution))
	})

	t.Run("nil buckets fall back to the shared distribution", func(t *testing.T) {
		m := MetricSpec{
			Workflow: &WorkflowMetrics{LatencyDistributionBuckets: nil},
		}
		assert.Same(t, sharedDistribution, m.GetWorkflowLatencyDistribution(log, sharedDistribution))
	})

	t.Run("empty buckets fall back to the shared distribution", func(t *testing.T) {
		m := MetricSpec{
			Workflow: &WorkflowMetrics{LatencyDistributionBuckets: new([]int{})},
		}
		assert.Same(t, sharedDistribution, m.GetWorkflowLatencyDistribution(log, sharedDistribution))
	})

	t.Run("set buckets override the shared distribution", func(t *testing.T) {
		m := MetricSpec{
			Workflow: &WorkflowMetrics{LatencyDistributionBuckets: new([]int{10, 20, 30})},
		}
		got := m.GetWorkflowLatencyDistribution(log, sharedDistribution)
		assert.Equal(t, view.Distribution([]float64{10, 20, 30}...).Buckets, got.Buckets)
		assert.NotSame(t, sharedDistribution, got)
	})

	t.Run("nil unit defaults to milliseconds (no scaling)", func(t *testing.T) {
		m := MetricSpec{
			Workflow: &WorkflowMetrics{
				LatencyDistributionBuckets: new([]int{1, 2, 3}),
				LatencyDistributionUnits:   nil,
			},
		}
		got := m.GetWorkflowLatencyDistribution(log, sharedDistribution)
		assert.Equal(t, view.Distribution([]float64{1, 2, 3}...).Buckets, got.Buckets)
	})

	t.Run("second unit scales buckets into milliseconds", func(t *testing.T) {
		unit := time.Second
		m := MetricSpec{
			Workflow: &WorkflowMetrics{
				LatencyDistributionBuckets: new([]int{1, 2, 5}),
				LatencyDistributionUnits:   &unit,
			},
		}
		got := m.GetWorkflowLatencyDistribution(log, sharedDistribution)
		assert.Equal(t, view.Distribution([]float64{1000, 2000, 5000}...).Buckets, got.Buckets)
	})

	t.Run("unit is ignored when no buckets are set", func(t *testing.T) {
		unit := time.Second
		m := MetricSpec{
			Workflow: &WorkflowMetrics{LatencyDistributionUnits: &unit},
		}
		assert.Same(t, sharedDistribution, m.GetWorkflowLatencyDistribution(log, sharedDistribution))
	})
}

func TestWorkflowMetricsUnmarshalLatencyDistributionUnits(t *testing.T) {
	t.Run("operator JSON encodes the unit as a metav1.Duration string", func(t *testing.T) {
		var m MetricSpec
		err := json.Unmarshal([]byte(`{"workflow":{"latencyDistributionBuckets":[1,2,3],"latencyDistributionUnits":"1s"}}`), &m)
		require.NoError(t, err)
		require.NotNil(t, m.Workflow)
		require.NotNil(t, m.Workflow.LatencyDistributionUnits)
		assert.Equal(t, time.Second, *m.Workflow.LatencyDistributionUnits)
		require.NotNil(t, m.Workflow.LatencyDistributionBuckets)
		assert.Equal(t, []int{1, 2, 3}, *m.Workflow.LatencyDistributionBuckets)
	})

	t.Run("standalone YAML decodes Go duration strings natively", func(t *testing.T) {
		var m MetricSpec
		err := yaml.Unmarshal([]byte("workflow:\n  latencyDistributionBuckets: [1, 2, 3]\n  latencyDistributionUnits: 1s\n"), &m)
		require.NoError(t, err)
		require.NotNil(t, m.Workflow)
		require.NotNil(t, m.Workflow.LatencyDistributionUnits)
		assert.Equal(t, time.Second, *m.Workflow.LatencyDistributionUnits)
	})
}

func TestMetricsGetHTTPPathMatching(t *testing.T) {
	t.Run("no http configuration, returns nil", func(t *testing.T) {
		m := MetricSpec{
			HTTP: nil,
		}
		assert.Nil(t, m.GetHTTPPathMatching())
	})

	t.Run("nil value, returns nil", func(t *testing.T) {
		m := MetricSpec{
			HTTP: &MetricHTTP{
				PathMatching: nil,
			},
		}
		assert.Nil(t, m.GetHTTPPathMatching())
	})

	t.Run("config is enabled", func(t *testing.T) {
		m := MetricSpec{
			HTTP: &MetricHTTP{
				PathMatching: []string{"/resource/1"},
			},
		}
		config := m.GetHTTPPathMatching()
		assert.Equal(t, []string{"/resource/1"}, config)
	})
}

func TestMetricsGetHTTPExcludeVerbs(t *testing.T) {
	t.Run("no configuration, returns false", func(t *testing.T) {
		m := MetricSpec{
			HTTP: nil,
		}
		assert.False(t, m.GetHTTPExcludeVerbs())
	})

	t.Run("nil value, returns false", func(t *testing.T) {
		m := MetricSpec{
			HTTP: &MetricHTTP{
				ExcludeVerbs: nil,
			},
		}
		assert.False(t, m.GetHTTPExcludeVerbs())
	})

	t.Run("config is enabled", func(t *testing.T) {
		m := MetricSpec{
			HTTP: &MetricHTTP{
				ExcludeVerbs: new(true),
			},
		}
		assert.True(t, m.GetHTTPExcludeVerbs())
	})

	t.Run("config is disabled", func(t *testing.T) {
		m := MetricSpec{
			HTTP: &MetricHTTP{
				ExcludeVerbs: new(false),
			},
		}
		assert.False(t, m.GetHTTPExcludeVerbs())
	})
}

func TestWorkflowStateRetentionPolicyUnmarshalJSON(t *testing.T) {
	t.Run("all fields with string durations", func(t *testing.T) {
		data := `{"anyTerminal":"1s","completed":"2h","failed":"30m","terminated":"168h"}`
		var p WorkflowStateRetentionPolicy
		require.NoError(t, json.Unmarshal([]byte(data), &p))

		require.NotNil(t, p.AnyTerminal)
		assert.Equal(t, time.Second, *p.AnyTerminal)

		require.NotNil(t, p.Completed)
		assert.Equal(t, 2*time.Hour, *p.Completed)

		require.NotNil(t, p.Failed)
		assert.Equal(t, 30*time.Minute, *p.Failed)

		require.NotNil(t, p.Terminated)
		assert.Equal(t, 168*time.Hour, *p.Terminated)
	})

	t.Run("partial fields", func(t *testing.T) {
		data := `{"anyTerminal":"5s"}`
		var p WorkflowStateRetentionPolicy
		require.NoError(t, json.Unmarshal([]byte(data), &p))

		require.NotNil(t, p.AnyTerminal)
		assert.Equal(t, 5*time.Second, *p.AnyTerminal)

		assert.Nil(t, p.Completed)
		assert.Nil(t, p.Failed)
		assert.Nil(t, p.Terminated)
	})

	t.Run("empty object", func(t *testing.T) {
		data := `{}`
		var p WorkflowStateRetentionPolicy
		require.NoError(t, json.Unmarshal([]byte(data), &p))

		assert.Nil(t, p.AnyTerminal)
		assert.Nil(t, p.Completed)
		assert.Nil(t, p.Failed)
		assert.Nil(t, p.Terminated)
	})

	t.Run("invalid duration string", func(t *testing.T) {
		data := `{"anyTerminal":"notaduration"}`
		var p WorkflowStateRetentionPolicy
		assert.Error(t, json.Unmarshal([]byte(data), &p))
	})

	t.Run("per-workflow entries", func(t *testing.T) {
		data := `{"anyTerminal":"1h","workflows":[{"name":"order","completed":"0s","failed":"720h"},{"name":"audit","anyTerminal":"2160h"},{"name":"legal","retainForever":true}]}`
		var p WorkflowStateRetentionPolicy
		require.NoError(t, json.Unmarshal([]byte(data), &p))

		require.NotNil(t, p.AnyTerminal)
		assert.Equal(t, time.Hour, *p.AnyTerminal)
		require.Len(t, p.Workflows, 3)

		assert.Equal(t, "order", p.Workflows[0].Name)
		require.NotNil(t, p.Workflows[0].Completed)
		assert.Equal(t, time.Duration(0), *p.Workflows[0].Completed)
		require.NotNil(t, p.Workflows[0].Failed)
		assert.Equal(t, 720*time.Hour, *p.Workflows[0].Failed)
		assert.Nil(t, p.Workflows[0].AnyTerminal)
		assert.Nil(t, p.Workflows[0].Terminated)

		assert.Equal(t, "audit", p.Workflows[1].Name)
		require.NotNil(t, p.Workflows[1].AnyTerminal)
		assert.Equal(t, 2160*time.Hour, *p.Workflows[1].AnyTerminal)
		assert.False(t, p.Workflows[1].RetainForever)

		assert.Equal(t, "legal", p.Workflows[2].Name)
		assert.True(t, p.Workflows[2].RetainForever)
		assert.Nil(t, p.Workflows[2].AnyTerminal)
	})
}

func TestWorkflowStateRetentionPolicyWorkflow(t *testing.T) {
	var nilPolicy *WorkflowStateRetentionPolicy
	assert.Nil(t, nilPolicy.Workflow("order"))

	completed, anyTerminal := time.Second, time.Hour
	p := &WorkflowStateRetentionPolicy{
		AnyTerminal: &anyTerminal,
		Workflows: []NamedWorkflowStateRetentionPolicy{
			{Name: "order", Completed: &completed},
		},
	}
	assert.Nil(t, p.Workflow("other"))

	assert.Nil(t, p.Workflow("other").Policy())

	got := p.Workflow("order")
	require.NotNil(t, got)
	assert.Equal(t, "order", got.Name)
	assert.Equal(t, &WorkflowStateRetentionPolicy{Completed: &completed}, got.Policy(),
		"the entry must not inherit app-wide values; fallback is the caller's job")
}

func TestHasSchedulerConcurrencyLimits(t *testing.T) {
	i32 := func(v int32) *int32 { return &v }

	var nilSpec *WorkflowSpec
	require.False(t, nilSpec.HasSchedulerConcurrencyLimits())
	require.False(t, (&WorkflowSpec{}).HasSchedulerConcurrencyLimits())
	require.False(t, (&WorkflowSpec{
		MaxConcurrentWorkflowInvocations: 5,
		MaxConcurrentActivityInvocations: 5,
	}).HasSchedulerConcurrencyLimits(), "per-host caps are worker-enforced and must not disable the fast path")
	require.False(t, (&WorkflowSpec{
		GlobalMaxConcurrentWorkflowInvocations: i32(0),
	}).HasSchedulerConcurrencyLimits(), "a non-positive global cap means unset")

	require.True(t, (&WorkflowSpec{GlobalMaxConcurrentWorkflowInvocations: i32(2)}).HasSchedulerConcurrencyLimits())
	require.True(t, (&WorkflowSpec{GlobalMaxConcurrentActivityInvocations: i32(2)}).HasSchedulerConcurrencyLimits())
	name := "wf"
	require.True(t, (&WorkflowSpec{
		WorkflowConcurrencyLimits: []NamedConcurrencyLimit{{Name: &name, MaxConcurrent: i32(1)}},
	}).HasSchedulerConcurrencyLimits())
	require.True(t, (&WorkflowSpec{
		ActivityConcurrencyLimits: []ActivityConcurrencyLimit{{Name: &name, MaxConcurrent: i32(1)}},
	}).HasSchedulerConcurrencyLimits())

	// Entries the scheduler ignores must not disable the fast path.
	require.False(t, (&WorkflowSpec{
		WorkflowConcurrencyLimits: []NamedConcurrencyLimit{{MaxConcurrent: i32(1)}},
	}).HasSchedulerConcurrencyLimits(), "nil name is not enforced")
	require.False(t, (&WorkflowSpec{
		WorkflowConcurrencyLimits: []NamedConcurrencyLimit{{Name: &name}},
	}).HasSchedulerConcurrencyLimits(), "nil max is not enforced")
	require.False(t, (&WorkflowSpec{
		ActivityConcurrencyLimits: []ActivityConcurrencyLimit{{Name: &name, MaxConcurrent: i32(0)}},
	}).HasSchedulerConcurrencyLimits(), "non-positive max is not enforced")
	require.True(t, (&WorkflowSpec{
		WorkflowConcurrencyLimits: []NamedConcurrencyLimit{{MaxConcurrent: i32(1)}, {Name: &name, MaxConcurrent: i32(1)}},
	}).HasSchedulerConcurrencyLimits(), "one enforced entry among ignored ones counts")
	require.False(t, (&WorkflowSpec{
		ActivityConcurrencyLimits: []ActivityConcurrencyLimit{{Name: &name, DispatchMode: new(ActivityDispatchModePull)}},
	}).HasSchedulerConcurrencyLimits(), "a dispatch-only entry is not a scheduler-enforced limit")
}

func TestActivityDispatchPull(t *testing.T) {
	email := "SendEmail"
	transcode := "Transcode"

	var nilSpec *WorkflowSpec
	require.False(t, nilSpec.ActivityDispatchPull(email))
	require.False(t, nilSpec.HasPullActivityDispatch())
	require.False(t, (&WorkflowSpec{}).ActivityDispatchPull(email))
	require.False(t, (&WorkflowSpec{}).HasPullActivityDispatch())

	appPull := &WorkflowSpec{ActivityDispatchMode: new(ActivityDispatchModePull)}
	require.True(t, appPull.ActivityDispatchPull(email))
	require.True(t, appPull.HasPullActivityDispatch())

	appPullOptOut := &WorkflowSpec{
		ActivityDispatchMode:      new(ActivityDispatchModePull),
		ActivityConcurrencyLimits: []ActivityConcurrencyLimit{{Name: &email, DispatchMode: new(ActivityDispatchModeHashed)}},
	}
	require.False(t, appPullOptOut.ActivityDispatchPull(email), "per-name hashed overrides app-wide pull")
	require.True(t, appPullOptOut.ActivityDispatchPull(transcode))
	require.True(t, appPullOptOut.HasPullActivityDispatch())

	perName := &WorkflowSpec{
		ActivityConcurrencyLimits: []ActivityConcurrencyLimit{
			{Name: &email, MaxConcurrent: new(int32(5))},
			{Name: &transcode, DispatchMode: new(ActivityDispatchModePull)},
		},
	}
	require.False(t, perName.ActivityDispatchPull(email), "an entry without dispatchMode inherits the app default")
	require.True(t, perName.ActivityDispatchPull(transcode))
	require.False(t, perName.ActivityDispatchPull("other"))
	require.True(t, perName.HasPullActivityDispatch())
}

func TestValidateWorkflowSpec(t *testing.T) {
	name := "SendEmail"
	conf := func(w *WorkflowSpec) *Configuration {
		c := LoadDefaultConfiguration()
		c.Spec.WorkflowSpec = w
		return c
	}

	require.NoError(t, conf(nil).validateWorkflowSpec())
	require.NoError(t, conf(&WorkflowSpec{}).validateWorkflowSpec())
	require.NoError(t, conf(&WorkflowSpec{ActivityDispatchMode: new(ActivityDispatchModeHashed)}).validateWorkflowSpec())
	require.NoError(t, conf(&WorkflowSpec{
		MaxConcurrentActivityInvocations: 2,
		ActivityDispatchMode:             new(ActivityDispatchModePull),
	}).validateWorkflowSpec())
	require.NoError(t, conf(&WorkflowSpec{
		MaxConcurrentActivityInvocations: 1,
		ActivityConcurrencyLimits:        []ActivityConcurrencyLimit{{Name: &name, DispatchMode: new(ActivityDispatchModePull)}},
	}).validateWorkflowSpec())

	err := conf(&WorkflowSpec{ActivityDispatchMode: new("random")}).validateWorkflowSpec()
	require.ErrorContains(t, err, `invalid workflow activityDispatchMode "random"`)
	// validate, which every loader calls, includes the workflow spec check.
	err = conf(&WorkflowSpec{ActivityDispatchMode: new("random")}).validate()
	require.ErrorContains(t, err, `invalid workflow activityDispatchMode "random"`)

	err = conf(&WorkflowSpec{
		MaxConcurrentActivityInvocations: 1,
		ActivityConcurrencyLimits:        []ActivityConcurrencyLimit{{Name: &name, DispatchMode: new("push")}},
	}).validateWorkflowSpec()
	require.ErrorContains(t, err, `invalid dispatchMode "push"`)

	require.NoError(t, conf(&WorkflowSpec{
		ActivityConcurrencyLimits: []ActivityConcurrencyLimit{{Name: &name}, {Name: &name}},
	}).validateWorkflowSpec(), "duplicate limits without a dispatchMode load as before")

	for _, limits := range [][]ActivityConcurrencyLimit{
		{{Name: &name, DispatchMode: new(ActivityDispatchModePull)}, {Name: &name}},
		{{Name: &name}, {Name: &name, DispatchMode: new(ActivityDispatchModeHashed)}},
	} {
		err = conf(&WorkflowSpec{
			MaxConcurrentActivityInvocations: 1,
			ActivityConcurrencyLimits:        limits,
		}).validateWorkflowSpec()
		require.ErrorContains(t, err, `duplicate activity name "SendEmail" with a dispatchMode`)
	}

	err = conf(&WorkflowSpec{
		MaxConcurrentActivityInvocations: 1,
		ActivityConcurrencyLimits:        []ActivityConcurrencyLimit{{DispatchMode: new(ActivityDispatchModePull)}},
	}).validateWorkflowSpec()
	require.ErrorContains(t, err, `dispatchMode "pull" in workflow activityConcurrencyLimits requires a name`)
	require.False(t, (&WorkflowSpec{
		ActivityConcurrencyLimits: []ActivityConcurrencyLimit{{DispatchMode: new(ActivityDispatchModePull)}},
	}).HasPullActivityDispatch(), "a nameless entry can never match an activity")

	err = conf(&WorkflowSpec{ActivityDispatchMode: new(ActivityDispatchModePull)}).validateWorkflowSpec()
	require.ErrorContains(t, err, "requires maxConcurrentActivityInvocations")

	err = conf(&WorkflowSpec{
		ActivityConcurrencyLimits: []ActivityConcurrencyLimit{{Name: &name, DispatchMode: new(ActivityDispatchModePull)}},
	}).validateWorkflowSpec()
	require.ErrorContains(t, err, "requires maxConcurrentActivityInvocations")

	err = conf(&WorkflowSpec{
		MaxConcurrentActivityInvocations: 0,
		ActivityDispatchMode:             new(ActivityDispatchModePull),
	}).validateWorkflowSpec()
	require.ErrorContains(t, err, "requires maxConcurrentActivityInvocations", "zero means unset")

	ttl := time.Hour
	retention := func(names ...string) *WorkflowSpec {
		w := &WorkflowSpec{StateRetentionPolicy: &WorkflowStateRetentionPolicy{}}
		for _, n := range names {
			w.StateRetentionPolicy.Workflows = append(w.StateRetentionPolicy.Workflows, NamedWorkflowStateRetentionPolicy{Name: n, Completed: &ttl})
		}
		return w
	}
	require.NoError(t, conf(retention()).validateWorkflowSpec())
	require.NoError(t, conf(retention("order", "audit")).validateWorkflowSpec())
	require.ErrorContains(t, conf(retention("order", "")).validateWorkflowSpec(),
		"workflow stateRetentionPolicy.workflows entries require a name")
	require.ErrorContains(t, conf(retention("order", "audit", "order")).validateWorkflowSpec(),
		`duplicate workflow name "order" in workflow stateRetentionPolicy.workflows`)
	require.ErrorContains(t, conf(&WorkflowSpec{StateRetentionPolicy: &WorkflowStateRetentionPolicy{
		Workflows: []NamedWorkflowStateRetentionPolicy{{Name: "order"}},
	}}).validateWorkflowSpec(), `workflow name "order" in workflow stateRetentionPolicy.workflows sets neither retainForever nor a retention duration`)
	require.NoError(t, conf(&WorkflowSpec{StateRetentionPolicy: &WorkflowStateRetentionPolicy{
		Workflows: []NamedWorkflowStateRetentionPolicy{{Name: "order", RetainForever: true}},
	}}).validateWorkflowSpec())
	sec := time.Second
	require.ErrorContains(t, conf(&WorkflowSpec{StateRetentionPolicy: &WorkflowStateRetentionPolicy{
		Workflows: []NamedWorkflowStateRetentionPolicy{{Name: "order", RetainForever: true, Completed: &sec}},
	}}).validateWorkflowSpec(), `workflow name "order" in workflow stateRetentionPolicy.workflows sets both retainForever and a retention duration`)
}

func TestLoadStandaloneConfigurationWorkflowRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: retention
spec:
  workflow:
    stateRetentionPolicy:
      anyTerminal: 1h
      workflows:
        - name: order
          completed: 0s
          failed: 720h
`), 0o600))
	c, err := LoadStandaloneConfiguration(path)
	require.NoError(t, err)
	p := c.Spec.WorkflowSpec.StateRetentionPolicy
	require.NotNil(t, p)
	require.Equal(t, time.Hour, *p.AnyTerminal)
	order := p.Workflow("order")
	require.NotNil(t, order)
	require.Equal(t, time.Duration(0), *order.Completed)
	require.Equal(t, 720*time.Hour, *order.Failed)
	require.Nil(t, order.AnyTerminal)
}

func TestLoadStandaloneConfigurationRejectsPullWithoutSlots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: pull
spec:
  workflow:
    activityDispatchMode: pull
`), 0o600))
	_, err := LoadStandaloneConfiguration(path)
	require.ErrorContains(t, err, "requires maxConcurrentActivityInvocations")

	require.NoError(t, os.WriteFile(path, []byte(`apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: pull
spec:
  workflow:
    maxConcurrentActivityInvocations: 3
    activityDispatchMode: pull
    activityConcurrencyLimits:
      - name: SendEmail
        maxConcurrent: 5
        dispatchMode: hashed
`), 0o600))
	c, err := LoadStandaloneConfiguration(path)
	require.NoError(t, err)
	require.True(t, c.Spec.WorkflowSpec.ActivityDispatchPull("Transcode"))
	require.False(t, c.Spec.WorkflowSpec.ActivityDispatchPull("SendEmail"))
	require.Equal(t, int32(5), *c.Spec.WorkflowSpec.ActivityConcurrencyLimits[0].MaxConcurrent)
}

func TestActorsSpecDecode(t *testing.T) {
	want := &ActorsSpec{
		StateStores: []ActorStateStoreBinding{
			{Name: "wallet-transactions", ActorTypes: []string{"TransactionActor", "AuditActor"}},
			{Name: "wallet-balance", ActorTypes: []string{"BalanceActor"}},
		},
	}

	t.Run("standalone YAML", func(t *testing.T) {
		config, err := LoadStandaloneConfiguration("./testdata/actor_state_stores_config.yaml")
		require.NoError(t, err)
		assert.Equal(t, want, config.Spec.ActorsSpec)
	})

	t.Run("operator JSON", func(t *testing.T) {
		var config Configuration
		require.NoError(t, json.Unmarshal([]byte(`{"spec":{"actors":{"stateStores":[`+
			`{"name":"wallet-transactions","actorTypes":["TransactionActor","AuditActor"]},`+
			`{"name":"wallet-balance","actorTypes":["BalanceActor"]}]}}}`), &config))
		assert.Equal(t, want, config.Spec.ActorsSpec)
	})

	t.Run("no actors section leaves ActorsSpec nil", func(t *testing.T) {
		config, err := LoadStandaloneConfiguration("./testdata/config.yaml")
		require.NoError(t, err)
		assert.Nil(t, config.Spec.ActorsSpec)
	})
}

func TestWorkflowSpecStateStoreDecode(t *testing.T) {
	t.Run("standalone YAML", func(t *testing.T) {
		config, err := LoadStandaloneConfiguration("./testdata/workflow_state_store_config.yaml")
		require.NoError(t, err)
		assert.Equal(t, "wallet-workflows", config.Spec.WorkflowSpec.GetStateStore())
	})

	t.Run("operator JSON", func(t *testing.T) {
		var config Configuration
		require.NoError(t, json.Unmarshal([]byte(`{"spec":{"workflow":{"stateStore":"wallet-workflows"}}}`), &config))
		assert.Equal(t, "wallet-workflows", config.Spec.WorkflowSpec.GetStateStore())
	})

	t.Run("no stateStore leaves it empty", func(t *testing.T) {
		config, err := LoadStandaloneConfiguration("./testdata/config.yaml")
		require.NoError(t, err)
		assert.Empty(t, config.Spec.WorkflowSpec.GetStateStore())
	})
}

func TestActorsSpecStateStoreByActorType(t *testing.T) {
	spec := &ActorsSpec{
		StateStores: []ActorStateStoreBinding{
			{Name: "wallet-transactions", ActorTypes: []string{"TransactionActor", "AuditActor"}},
			{Name: "wallet-balance", ActorTypes: []string{"BalanceActor"}},
		},
	}
	want := map[string]string{
		"TransactionActor": "wallet-transactions",
		"AuditActor":       "wallet-transactions",
		"BalanceActor":     "wallet-balance",
	}

	t.Run("nil spec has no bindings", func(t *testing.T) {
		var nilSpec *ActorsSpec
		got := nilSpec.StateStoreByActorType()
		assert.Empty(t, got)
		_, ok := got["Any"]
		assert.False(t, ok)
	})

	t.Run("maps every actor type to its store", func(t *testing.T) {
		assert.Equal(t, want, spec.StateStoreByActorType())
	})

	t.Run("returns a fresh map on every call", func(t *testing.T) {
		m1 := spec.StateStoreByActorType()
		m1["BalanceActor"] = "hacked"
		delete(m1, "TransactionActor")
		assert.Equal(t, want, spec.StateStoreByActorType())
	})
}

func TestActorsSpecValidate(t *testing.T) {
	valid := func() *ActorsSpec {
		return &ActorsSpec{StateStores: []ActorStateStoreBinding{
			{Name: "wallet-transactions", ActorTypes: []string{"TransactionActor", "AuditActor"}},
			{Name: "wallet-balance", ActorTypes: []string{"BalanceActor"}},
		}}
	}

	tests := []struct {
		name    string
		spec    *ActorsSpec
		wantErr []string
	}{
		{name: "nil spec", spec: nil},
		{name: "empty spec", spec: &ActorsSpec{}},
		{name: "valid bindings", spec: valid()},
		{
			name:    "empty store name",
			spec:    &ActorsSpec{StateStores: []ActorStateStoreBinding{{ActorTypes: []string{"A"}}}},
			wantErr: []string{"stateStores[0]", "name"},
		},
		{
			name:    "no actor types",
			spec:    &ActorsSpec{StateStores: []ActorStateStoreBinding{{Name: "s1"}}},
			wantErr: []string{"stateStores[0]", `"s1"`, "actorTypes"},
		},
		{
			name:    "empty actor type",
			spec:    &ActorsSpec{StateStores: []ActorStateStoreBinding{{Name: "s1", ActorTypes: []string{""}}}},
			wantErr: []string{"stateStores[0]", `"s1"`, "empty"},
		},
		{
			name:    "same actor type twice in one binding",
			spec:    &ActorsSpec{StateStores: []ActorStateStoreBinding{{Name: "s1", ActorTypes: []string{"A", "A"}}}},
			wantErr: []string{`actor type "A" is listed more than once`, `"s1"`},
		},
		{
			name: "same actor type in two bindings",
			spec: &ActorsSpec{StateStores: []ActorStateStoreBinding{
				{Name: "s1", ActorTypes: []string{"A"}},
				{Name: "s2", ActorTypes: []string{"A"}},
			}},
			wantErr: []string{`actor type "A" is bound to more than one state store: "s1" and "s2"`},
		},
		{
			name: "same actor type twice in the second of two bindings",
			spec: &ActorsSpec{StateStores: []ActorStateStoreBinding{
				{Name: "s1", ActorTypes: []string{"A"}},
				{Name: "s2", ActorTypes: []string{"A", "A"}},
			}},
			wantErr: []string{`actor type "A" is bound to more than one state store: "s1" and "s2"`, `"A" is listed more than once`},
		},
		{
			name:    "internal actor type",
			spec:    &ActorsSpec{StateStores: []ActorStateStoreBinding{{Name: "s1", ActorTypes: []string{"dapr.internal.ns.app.workflow"}}}},
			wantErr: []string{`"dapr.internal.ns.app.workflow" is reserved for Dapr internal actors`},
		},
		{
			name:    "bare dapr.internal actor type",
			spec:    &ActorsSpec{StateStores: []ActorStateStoreBinding{{Name: "s1", ActorTypes: []string{"dapr.internal"}}}},
			wantErr: []string{`"dapr.internal" is reserved for Dapr internal actors`},
		},
		{
			name:    "a type merely starting with dapr.internal is allowed",
			spec:    &ActorsSpec{StateStores: []ActorStateStoreBinding{{Name: "s1", ActorTypes: []string{"dapr.internalish"}}}},
			wantErr: nil,
		},
		{
			name: "every violation is reported",
			spec: &ActorsSpec{StateStores: []ActorStateStoreBinding{
				{ActorTypes: []string{"A"}},
				{Name: "s2", ActorTypes: []string{"dapr.internal.x"}},
			}},
			wantErr: []string{"stateStores[0]", `"dapr.internal.x" is reserved`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.spec.Validate()
			if len(tt.wantErr) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, want := range tt.wantErr {
				assert.Equalf(t, 1, strings.Count(err.Error(), want), "want %q exactly once in %q", want, err)
			}
		})
	}
}

// fakeOperatorClient serves a fixed configuration. Embedding the interface
// implements only the method under test.
type fakeOperatorClient struct {
	operatorv1pb.OperatorClient
	resp []byte
}

func (f *fakeOperatorClient) GetConfiguration(context.Context, *operatorv1pb.GetConfigurationRequest, ...grpc.CallOption) (*operatorv1pb.GetConfigurationResponse, error) {
	return &operatorv1pb.GetConfigurationResponse{Configuration: f.resp}, nil
}

func TestLoadKubernetesConfiguration(t *testing.T) {
	// "carries bindings" and "no actors section" characterize the existing
	// decoding; "rejects duplicate actor type" drives the validation.
	t.Run("carries bindings", func(t *testing.T) {
		client := &fakeOperatorClient{resp: []byte(`{"kind":"Configuration","metadata":{"name":"c"},"spec":{"actors":{"stateStores":[
			{"name":"wallet-transactions","actorTypes":["TransactionActor"]},
			{"name":"wallet-balance","actorTypes":["BalanceActor"]}]}}}`)}
		conf, res, err := LoadKubernetesConfiguration("c", "default", client)
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, &ActorsSpec{StateStores: []ActorStateStoreBinding{
			{Name: "wallet-transactions", ActorTypes: []string{"TransactionActor"}},
			{Name: "wallet-balance", ActorTypes: []string{"BalanceActor"}},
		}}, conf.Spec.ActorsSpec)
	})

	t.Run("rejects duplicate actor type across bindings", func(t *testing.T) {
		client := &fakeOperatorClient{resp: []byte(`{"kind":"Configuration","metadata":{"name":"c"},"spec":{"actors":{"stateStores":[
			{"name":"s1","actorTypes":["A"]},
			{"name":"s2","actorTypes":["A"]}]}}}`)}
		conf, res, err := LoadKubernetesConfiguration("c", "default", client)
		require.ErrorContains(t, err, `actor type "A" is bound to more than one state store`)
		assert.Nil(t, conf)
		assert.Nil(t, res)
	})

	t.Run("no actors section", func(t *testing.T) {
		client := &fakeOperatorClient{resp: []byte(`{"kind":"Configuration","metadata":{"name":"c"},"spec":{}}`)}
		conf, _, err := LoadKubernetesConfiguration("c", "default", client)
		require.NoError(t, err)
		assert.Nil(t, conf.Spec.ActorsSpec)
	})

	t.Run("operator-marshalled CRD carries bindings", func(t *testing.T) {
		// The operator serves the Configuration CRD marshalled as JSON
		// (pkg/operator/api/configurations.go), so the CRD type must carry
		// spec.actors for the bindings to reach daprd in Kubernetes mode.
		cfg := configapi.Configuration{
			Spec: configapi.ConfigurationSpec{
				ActorsSpec: &configapi.ActorsSpec{
					StateStores: []configapi.ActorStateStoreBinding{
						{Name: "wallet-balance", ActorTypes: []string{"BalanceActor"}},
					},
				},
			},
		}
		b, err := json.Marshal(&cfg)
		require.NoError(t, err)

		conf, res, err := LoadKubernetesConfiguration("c", "default", &fakeOperatorClient{resp: b})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"BalanceActor": "wallet-balance"}, conf.Spec.ActorsSpec.StateStoreByActorType())
		require.NotNil(t, res.Spec.ActorsSpec)
		assert.Equal(t, cfg.Spec.ActorsSpec, res.Spec.ActorsSpec)
	})

	t.Run("operator-marshalled CRD carries the workflow state store", func(t *testing.T) {
		cfg := configapi.Configuration{
			Spec: configapi.ConfigurationSpec{
				WorkflowSpec: &configapi.WorkflowSpec{StateStore: "wallet-workflows"},
			},
		}
		b, err := json.Marshal(&cfg)
		require.NoError(t, err)

		conf, res, err := LoadKubernetesConfiguration("c", "default", &fakeOperatorClient{resp: b})
		require.NoError(t, err)
		assert.Equal(t, "wallet-workflows", conf.Spec.WorkflowSpec.GetStateStore())
		require.NotNil(t, res.Spec.WorkflowSpec)
		assert.Equal(t, "wallet-workflows", res.Spec.WorkflowSpec.StateStore)
	})
}

func TestActivitySentPriority(t *testing.T) {
	var nilSpec *WorkflowSpec
	level, weight := nilSpec.ActivitySentPriority("wf", "act", "", 0)
	require.Empty(t, level)
	require.Zero(t, weight)
	level, weight = (&WorkflowSpec{}).ActivitySentPriority("wf", "act", "", 0)
	require.Empty(t, level)
	require.Zero(t, weight)
	level, weight = nilSpec.ActivitySentPriority("wf", "act", PriorityLevelLow, 4)
	require.Equal(t, PriorityLevelLow, level, "no config: what the workflow was started with")
	require.Equal(t, uint32(4), weight)

	spec := &WorkflowSpec{Priority: &WorkflowPriority{
		Default: &PriorityValues{PriorityLevel: new(PriorityLevelHigh), FairnessWeight: new(uint32(2))},
		Workflows: []NamedPriorityValues{
			{Name: new("critical-wf"), PriorityLevel: new(PriorityLevelCritical)},
			{Name: new("heavy-wf"), FairnessWeight: new(uint32(7))},
		},
		Activities: []NamedPriorityValues{
			{Name: new("weighted"), FairnessWeight: new(uint32(3))},
			{Name: new("background"), PriorityLevel: new(PriorityLevelBackground), FairnessWeight: new(uint32(5))},
		},
	}}

	check := func(workflow, activity, startLevel string, startWeight uint32, wantLevel string, wantWeight uint32, msg string) {
		t.Helper()
		level, weight := spec.ActivitySentPriority(workflow, activity, startLevel, startWeight)
		require.Equal(t, wantLevel, level, msg)
		require.Equal(t, wantWeight, weight, msg)
	}
	check("other-wf", "other", "", 0, "", 0, "nothing of its own: nothing sent, the receiving app applies its default")
	check("critical-wf", "other", "", 0, PriorityLevelCritical, 0, "level from the calling workflow, no weight sent")
	check("critical-wf", "weighted", "", 0, PriorityLevelCritical, 3, "own weight, level from the calling workflow")
	check("heavy-wf", "weighted", "", 0, "", 3, "own weight beats the workflow's weight")
	check("heavy-wf", "other", "", 0, "", 7, "weight from the calling workflow")
	check("critical-wf", "background", "", 0, PriorityLevelBackground, 5, "own values beat the workflow's")

	check("other-wf", "other", PriorityLevelLow, 4, PriorityLevelLow, 4, "started with values and no entries: they are sent")
	check("other-wf", "other", PriorityLevelLow, 0, PriorityLevelLow, 0, "started with a level only: no weight sent")
	check("other-wf", "other", "", 4, "", 4, "started with a weight only: no level sent")
	check("critical-wf", "other", PriorityLevelLow, 4, PriorityLevelCritical, 4, "the workflow's entry beats what it was started with, field by field")
	check("heavy-wf", "other", PriorityLevelLow, 4, PriorityLevelLow, 7, "the workflow's weight beats the started weight, the started level stays")
	check("other-wf", "weighted", PriorityLevelLow, 4, PriorityLevelLow, 3, "the activity's entry beats what the workflow was started with")
	check("other-wf", "background", PriorityLevelCritical, 4, PriorityLevelBackground, 5, "the activity's entry beats both started values")
}

func TestActivityReceivedPriority(t *testing.T) {
	var nilSpec *WorkflowSpec
	level, weight := nilSpec.ActivityReceivedPriority("act", PriorityLevelLow, 4)
	require.Equal(t, PriorityLevelLow, level, "no config: what was sent")
	require.Equal(t, uint32(4), weight)

	spec := &WorkflowSpec{Priority: &WorkflowPriority{
		Default:   &PriorityValues{PriorityLevel: new(PriorityLevelHigh), FairnessWeight: new(uint32(2))},
		Workflows: []NamedPriorityValues{{Name: new("act"), PriorityLevel: new(PriorityLevelCritical)}},
		Activities: []NamedPriorityValues{
			{Name: new("weighted"), FairnessWeight: new(uint32(3))},
			{Name: new("background"), PriorityLevel: new(PriorityLevelBackground), FairnessWeight: new(uint32(5))},
		},
	}}
	check := func(activity, sentLevel string, sentWeight uint32, wantLevel string, wantWeight uint32, msg string) {
		t.Helper()
		level, weight := spec.ActivityReceivedPriority(activity, sentLevel, sentWeight)
		require.Equal(t, wantLevel, level, msg)
		require.Equal(t, wantWeight, weight, msg)
	}
	check("act", "", 0, PriorityLevelHigh, 2, "nothing sent and no entry: this app's default, not the workflow entry of the same name")
	check("act", PriorityLevelLow, 4, PriorityLevelLow, 4, "what was sent beats this app's default")
	check("act", PriorityLevelLow, 0, PriorityLevelLow, 2, "a sent level only: weight from this app's default")
	check("weighted", PriorityLevelLow, 4, PriorityLevelLow, 3, "own entry beats what was sent, field by field")
	check("background", PriorityLevelCritical, 9, PriorityLevelBackground, 5, "own entry beats both sent values")
	check("act", "urgent", 5000, PriorityLevelHigh, 2, "invalid sent values are ignored")
}

func TestPriorityIgnoresInvalidStartValues(t *testing.T) {
	spec := &WorkflowSpec{Priority: &WorkflowPriority{
		Default: &PriorityValues{PriorityLevel: new(PriorityLevelHigh), FairnessWeight: new(uint32(2))},
	}}
	for _, l := range []string{"urgent", " high", "lo", "Critical", "CRITICAL"} {
		level, _ := spec.WorkflowPriority("wf", l, 0)
		require.Equal(t, PriorityLevelHigh, level, l)
		level, _ = spec.ActivitySentPriority("wf", "act", l, 0)
		require.Empty(t, level, l)
		level, _ = spec.ActivityReceivedPriority("act", l, 0)
		require.Equal(t, PriorityLevelHigh, level, l)
	}
	level, _ := spec.WorkflowPriority("wf", PriorityLevelCritical, 0)
	require.Equal(t, PriorityLevelCritical, level, "an exact name applies")
	level, _ = spec.ActivitySentPriority("wf", "act", PriorityLevelCritical, 0)
	require.Equal(t, PriorityLevelCritical, level)
	level, _ = spec.ActivityReceivedPriority("act", PriorityLevelCritical, 0)
	require.Equal(t, PriorityLevelCritical, level)
	for _, w := range []uint32{1001, 5000, 4294967295} {
		_, weight := spec.WorkflowPriority("wf", "", w)
		require.Equal(t, uint32(2), weight, w)
		_, weight = spec.ActivitySentPriority("wf", "act", "", w)
		require.Zero(t, weight, w)
	}
	level, weight := spec.WorkflowPriority("wf", PriorityLevelLow, 1000)
	require.Equal(t, PriorityLevelLow, level, "valid start values still apply")
	require.Equal(t, uint32(1000), weight)
}

func TestWorkflowPriority(t *testing.T) {
	var nilSpec *WorkflowSpec
	level, weight := nilSpec.WorkflowPriority("wf", "", 0)
	require.Empty(t, level)
	require.Zero(t, weight)
	level, weight = nilSpec.WorkflowPriority("wf", PriorityLevelLow, 4)
	require.Equal(t, PriorityLevelLow, level, "no config: what the workflow was started with")
	require.Equal(t, uint32(4), weight)

	spec := &WorkflowSpec{Priority: &WorkflowPriority{
		Default: &PriorityValues{PriorityLevel: new(PriorityLevelHigh), FairnessWeight: new(uint32(2))},
		Workflows: []NamedPriorityValues{
			{Name: new("critical-wf"), PriorityLevel: new(PriorityLevelCritical)},
			{Name: new("heavy-wf"), FairnessWeight: new(uint32(7))},
		},
		Activities: []NamedPriorityValues{
			{Name: new("critical-wf"), PriorityLevel: new(PriorityLevelBackground), FairnessWeight: new(uint32(5))},
		},
	}}

	check := func(workflow, startLevel string, startWeight uint32, wantLevel string, wantWeight uint32, msg string) {
		t.Helper()
		level, weight := spec.WorkflowPriority(workflow, startLevel, startWeight)
		require.Equal(t, wantLevel, level, msg)
		require.Equal(t, wantWeight, weight, msg)
	}
	check("other-wf", "", 0, PriorityLevelHigh, 2, "nothing of its own: the default")
	check("critical-wf", "", 0, PriorityLevelCritical, 2, "own level, weight from the default, the activity entry of the same name is ignored")
	check("heavy-wf", "", 0, PriorityLevelHigh, 7, "own weight, level from the default")
	check("other-wf", PriorityLevelLow, 4, PriorityLevelLow, 4, "started with values: they beat the default")
	check("critical-wf", PriorityLevelLow, 4, PriorityLevelCritical, 4, "own level beats the started level, the started weight stays")
	check("heavy-wf", PriorityLevelLow, 4, PriorityLevelLow, 7, "own weight beats the started weight, the started level stays")
}

func TestWorkflowSentPriority(t *testing.T) {
	spec := &WorkflowSpec{Priority: &WorkflowPriority{
		Default:   &PriorityValues{PriorityLevel: new(PriorityLevelHigh), FairnessWeight: new(uint32(2))},
		Workflows: []NamedPriorityValues{{Name: new("critical-wf"), PriorityLevel: new(PriorityLevelCritical)}},
	}}

	check := func(workflow, startLevel string, startWeight uint32, wantLevel string, wantWeight uint32, msg string) {
		t.Helper()
		level, weight := spec.WorkflowSentPriority(workflow, startLevel, startWeight)
		require.Equal(t, wantLevel, level, msg)
		require.Equal(t, wantWeight, weight, msg)
	}
	check("other-wf", "", 0, "", 0, "nothing of its own: the default is not sent")
	check("critical-wf", "", 0, PriorityLevelCritical, 0, "own level, no weight sent")
	check("other-wf", PriorityLevelLow, 4, PriorityLevelLow, 4, "started with values: they are sent")
	check("critical-wf", PriorityLevelLow, 4, PriorityLevelCritical, 4, "own level beats the started level, the started weight stays")

	level, weight := (*WorkflowSpec)(nil).WorkflowSentPriority("wf", PriorityLevelLow, 4)
	require.Equal(t, PriorityLevelLow, level, "no config: what the workflow was started with")
	require.Equal(t, uint32(4), weight)
}

func TestPriorityLevelEnums(t *testing.T) {
	for _, name := range PriorityLevels {
		got, ok := PriorityLevelOf(PriorityLevelEnum(name))
		require.True(t, ok, name)
		require.Equal(t, name, got, "every name round trips through its enum")
	}
	require.Equal(t, protos.PriorityLevel_PRIORITY_LEVEL_UNSPECIFIED, PriorityLevelEnum("CRITICAL"), "names are case sensitive")
	require.Equal(t, protos.PriorityLevel_PRIORITY_LEVEL_UNSPECIFIED, PriorityLevelEnum("urgent"), "an unknown name is unspecified")
	_, ok := PriorityLevelOf(protos.PriorityLevel_PRIORITY_LEVEL_UNSPECIFIED)
	require.False(t, ok, "unspecified has no name")
	_, ok = PriorityLevelOf(protos.PriorityLevel(42))
	require.False(t, ok, "nor does a value the enum lacks")
}

func TestValidateWorkflowPriority(t *testing.T) {
	conf := func(p *WorkflowPriority) *Configuration {
		c := LoadDefaultConfiguration()
		c.Spec.WorkflowSpec = &WorkflowSpec{Priority: p}
		return c
	}

	require.NoError(t, conf(nil).validateWorkflowSpec())
	require.NoError(t, conf(&WorkflowPriority{}).validateWorkflowSpec())
	require.Equal(t, []string{"critical", "high", "normal", "low", "background"}, PriorityLevels)
	for _, level := range PriorityLevels {
		require.NoError(t, conf(&WorkflowPriority{
			Default:    &PriorityValues{PriorityLevel: new(level)},
			Workflows:  []NamedPriorityValues{{Name: new("a"), PriorityLevel: new(level)}},
			Activities: []NamedPriorityValues{{Name: new("a"), PriorityLevel: new(level)}},
		}).validateWorkflowSpec(), level)
	}
	require.NoError(t, conf(&WorkflowPriority{
		Default:    &PriorityValues{PriorityLevel: new(PriorityLevelLow), FairnessWeight: new(uint32(MaxFairnessWeight))},
		Workflows:  []NamedPriorityValues{{Name: new("a"), PriorityLevel: new(PriorityLevelCritical)}, {Name: new("b"), FairnessWeight: new(uint32(1))}},
		Activities: []NamedPriorityValues{{Name: new("a")}},
	}).validateWorkflowSpec(), "the same name may appear in workflows and activities")

	err := conf(&WorkflowPriority{Default: &PriorityValues{PriorityLevel: new("urgent")}}).validateWorkflowSpec()
	require.ErrorContains(t, err, `invalid priorityLevel "urgent" in workflow priority default: must be one of critical, high, normal, low, background`)

	err = conf(&WorkflowPriority{Workflows: []NamedPriorityValues{{Name: new("a"), PriorityLevel: new("urgent")}}}).validateWorkflowSpec()
	require.ErrorContains(t, err, `invalid priorityLevel "urgent" in workflow priority workflows entry "a"`)

	for _, level := range []string{"Critical", "HIGH", "Background"} {
		err = conf(&WorkflowPriority{Default: &PriorityValues{PriorityLevel: new(level)}}).validateWorkflowSpec()
		require.ErrorContains(t, err, fmt.Sprintf("invalid priorityLevel %q in workflow priority default", level), "names are case sensitive, as the CRD enum is")
		err = conf(&WorkflowPriority{Workflows: []NamedPriorityValues{{Name: new("a"), PriorityLevel: new(level)}}}).validateWorkflowSpec()
		require.ErrorContains(t, err, fmt.Sprintf(`invalid priorityLevel %q in workflow priority workflows entry "a"`, level))
	}

	err = conf(&WorkflowPriority{Default: &PriorityValues{FairnessWeight: new(uint32(0))}}).validateWorkflowSpec()
	require.ErrorContains(t, err, "invalid fairnessWeight 0 in workflow priority default: must be between 1 and 1000")

	err = conf(&WorkflowPriority{Activities: []NamedPriorityValues{{Name: new("a"), FairnessWeight: new(uint32(1001))}}}).validateWorkflowSpec()
	require.ErrorContains(t, err, `invalid fairnessWeight 1001 in workflow priority activities entry "a"`)

	for _, w := range []uint32{1, 2, 500, 1000} {
		require.NoError(t, conf(&WorkflowPriority{Default: &PriorityValues{FairnessWeight: new(w)}}).validateWorkflowSpec(), w)
	}
	for _, w := range []uint32{0, 1001, 100000} {
		require.ErrorContains(t, conf(&WorkflowPriority{Default: &PriorityValues{FairnessWeight: new(w)}}).validateWorkflowSpec(), "invalid fairnessWeight", w)
	}

	err = conf(&WorkflowPriority{Activities: []NamedPriorityValues{{Name: new("a")}, {Name: new("a")}}}).validateWorkflowSpec()
	require.ErrorContains(t, err, `duplicate name "a" in workflow priority activities`)

	err = conf(&WorkflowPriority{Workflows: []NamedPriorityValues{{Name: new("a")}, {Name: new("a"), FairnessWeight: new(uint32(2))}}}).validateWorkflowSpec()
	require.ErrorContains(t, err, `duplicate name "a" in workflow priority workflows`)

	err = conf(&WorkflowPriority{Workflows: []NamedPriorityValues{{PriorityLevel: new(PriorityLevelHigh)}}}).validateWorkflowSpec()
	require.ErrorContains(t, err, "workflow priority workflows entry requires a name")

	err = conf(&WorkflowPriority{Activities: []NamedPriorityValues{{Name: new("")}}}).validateWorkflowSpec()
	require.ErrorContains(t, err, "workflow priority activities entry requires a name")
}

func TestLoadStandaloneConfigurationPriority(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: priority
spec:
  workflow:
    priority:
      default:
        priorityLevel: high
      workflows:
        - name: PaymentTransfer
          priorityLevel: critical
      activities:
        - name: SendReceipt
          fairnessWeight: 3
`), 0o600))
	c, err := LoadStandaloneConfiguration(path)
	require.NoError(t, err)
	level, weight := c.Spec.WorkflowSpec.ActivitySentPriority("PaymentTransfer", "SendReceipt", "", 0)
	require.Equal(t, PriorityLevelCritical, level)
	require.InDelta(t, 3, weight, 1e-6)
	level, weight = c.Spec.WorkflowSpec.WorkflowPriority("Other", "", 0)
	require.Equal(t, PriorityLevelHigh, level)
	require.Zero(t, weight)

	require.NoError(t, os.WriteFile(path, []byte(`apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: priority
spec:
  workflow:
    priority:
      activities:
        - name: SendReceipt
          fairnessWeight: 0
`), 0o600))
	_, err = LoadStandaloneConfiguration(path)
	require.ErrorContains(t, err, "invalid fairnessWeight 0")
}

func TestStringToHeader(t *testing.T) {
	t.Run("single header", func(t *testing.T) {
		headers, err := StringToHeader("api-key=abc123")
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"api-key": "abc123"}, headers)
	})

	t.Run("multiple headers", func(t *testing.T) {
		headers, err := StringToHeader("api-key=abc123,x-tenant=acme")
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"api-key": "abc123", "x-tenant": "acme"}, headers)
	})

	t.Run("trims whitespace around key and value", func(t *testing.T) {
		headers, err := StringToHeader(" api-key = abc123 ")
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"api-key": "abc123"}, headers)
	})

	t.Run("percent decodes the value", func(t *testing.T) {
		headers, err := StringToHeader("x-note=hello%20world")
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"x-note": "hello world"}, headers)
	})

	t.Run("empty value is allowed", func(t *testing.T) {
		headers, err := StringToHeader("x-empty=")
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"x-empty": ""}, headers)
	})

	t.Run("missing equals sign returns an error naming the bad entry", func(t *testing.T) {
		_, err := StringToHeader("api-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "api-key")
	})

	t.Run("invalid header key returns an error naming the bad key", func(t *testing.T) {
		_, err := StringToHeader("bad key=abc123")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bad key")
	})

	t.Run("invalid percent encoding returns an error naming the bad value", func(t *testing.T) {
		_, err := StringToHeader("x-note=%zz")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "%zz")
	})
}

func TestIsValidHeaderKey(t *testing.T) {
	assert.True(t, isValidHeaderKey("api-key"))
	assert.True(t, isValidHeaderKey("X-Tenant-Id"))
	assert.True(t, isValidHeaderKey("a!#$%&'*+-.^_`|~9"))
	assert.False(t, isValidHeaderKey(""), "empty key is invalid")
	assert.False(t, isValidHeaderKey("bad key"), "space is not a token char")
	assert.False(t, isValidHeaderKey("bad:key"), "colon is not a token char")
	assert.False(t, isValidHeaderKey("bad/key"), "slash is not a token char")
}
