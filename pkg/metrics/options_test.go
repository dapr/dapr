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

package metrics

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOptions(t *testing.T) {
	t.Run("default options", func(t *testing.T) {
		o := DefaultFlagOptions()
		assert.Equal(t, "9090", o.port)
		assert.True(t, o.enabled)
	})

	t.Run("attaching metrics related cmd flags", func(t *testing.T) {
		o := DefaultFlagOptions()

		metricsPortAsserted := false
		testStringVarFn := func(p *string, name string, value string, usage string) {
			if name == "metrics-port" && value == defaultMetricsPort {
				metricsPortAsserted = true
			}
		}

		metricsEnabledAsserted := false
		testBoolVarFn := func(p *bool, name string, value bool, usage string) {
			if name == "enable-metrics" && value == defaultMetricsEnabled {
				metricsEnabledAsserted = true
			}
		}

		o.AttachCmdFlags(testStringVarFn, testBoolVarFn)

		// assert
		assert.True(t, metricsPortAsserted)
		assert.True(t, metricsEnabledAsserted)
	})

	t.Run("metrics-listen-address flag", func(t *testing.T) {
		for expected, o := range map[string]*FlagOptions{
			"0.0.0.0":   DefaultFlagOptions(),
			"localhost": DefaultFlagOptions().WithListenAddress("localhost"),
		} {
			o.AttachCmdFlags(func(p *string, name string, value string, usage string) {
				if name == "metrics-listen-address" {
					assert.Equal(t, expected, value)
				}
			}, func(p *bool, name string, value bool, usage string) {})
			assert.Equal(t, expected, o.ListenAddress())
		}
	})
}
