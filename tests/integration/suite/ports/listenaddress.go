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

package ports

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/binary"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/ports"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/dapr/utils"
)

func init() {
	suite.Register(new(listenaddress))
}

// listenaddress tests that control plane services without listen address flags
// listen on localhost only, or on the address in the environment variable, and
// that the metrics server uses its own flag.
type listenaddress struct{}

func (l *listenaddress) Setup(t *testing.T) []framework.Option {
	return nil
}

func (l *listenaddress) Run(t *testing.T, ctx context.Context) {
	hostAddress, err := utils.GetHostAddress()
	if err != nil || net.ParseIP(hostAddress).IsLoopback() {
		t.Skip("needs an address other than localhost")
	}

	services := map[string]func(t *testing.T, fp *ports.Ports) []string{
		"placement": func(t *testing.T, fp *ports.Ports) []string {
			return []string{
				"--id=dapr-placement-0",
				"--initial-cluster=dapr-placement-0=127.0.0.1:" + strconv.Itoa(fp.Port(t)),
			}
		},
		"scheduler": func(t *testing.T, fp *ports.Ports) []string {
			dataDir := t.TempDir()
			require.NoError(t, os.Chmod(dataDir, 0o700))
			return []string{
				"--id=dapr-scheduler-server-0",
				"--etcd-data-dir=" + dataDir,
				"--etcd-client-port=" + strconv.Itoa(fp.Port(t)),
				"--etcd-initial-cluster=dapr-scheduler-server-0=http://127.0.0.1:" + strconv.Itoa(fp.Port(t)),
			}
		},
		"sentry": func(t *testing.T, fp *ports.Ports) []string {
			config := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(config, []byte(`apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: sentryconfig
`), 0o600))
			return []string{
				"--config=" + config,
				"--issuer-credentials=" + t.TempDir(),
			}
		},
	}

	dialer := net.Dialer{Timeout: time.Second * 5}
	dial := func(host string, port int) error {
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return err
		}
		return conn.Close()
	}

	for service, serviceArgs := range services {
		for name, test := range map[string]struct {
			envs []string
			args []string
			// public are the servers that other hosts can connect to.
			public []string
		}{
			"default": {},
			"environment variable": {
				envs:   []string{utils.ControlPlaneListenAddrEnvVar, "0.0.0.0"},
				public: []string{"port", "healthz-port", "metrics-port"},
			},
			"metrics flag": {
				args:   []string{"--metrics-listen-address=0.0.0.0"},
				public: []string{"metrics-port"},
			},
		} {
			t.Run(service+"/"+name, func(t *testing.T) {
				fp := ports.Reserve(t, 5)
				servicePorts := map[string]int{
					"port":         fp.Port(t),
					"healthz-port": fp.Port(t),
					"metrics-port": fp.Port(t),
				}

				args := append(serviceArgs(t, fp), test.args...)
				for flag, port := range servicePorts {
					args = append(args, "--"+flag+"="+strconv.Itoa(port))
				}

				envs := append([]string{"NAMESPACE", "default"}, test.envs...)
				proc := exec.New(t, binary.EnvValue(service), args, exec.WithEnvVars(t, envs...))
				fp.Free(t)
				proc.Run(t, ctx)
				t.Cleanup(func() { proc.Cleanup(t) })

				for flag, port := range servicePorts {
					assert.EventuallyWithT(t, func(c *assert.CollectT) {
						assert.NoError(c, dial("localhost", port))
					}, time.Second*20, time.Millisecond*10, flag)
				}

				for flag, port := range servicePorts {
					if slices.Contains(test.public, flag) {
						assert.NoError(t, dial(hostAddress, port), flag)
					} else {
						assert.Error(t, dial(hostAddress, port), flag)
					}
				}
			})
		}
	}
}
