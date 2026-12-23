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

package handoff

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	v1pb "github.com/dapr/dapr/pkg/proto/placement/v1"
	"github.com/dapr/dapr/pkg/security/fake"
)

func TestKubernetesPresence(t *testing.T) {
	t.Parallel()

	h := New(Options{})

	assert.False(t, h.PlacementPresent())

	h.SetKubernetesPresence(true)
	assert.True(t, h.PlacementPresent())

	h.SetKubernetesPresence(false)
	assert.False(t, h.PlacementPresent())
}

func TestPresenceResetsAdvertised(t *testing.T) {
	t.Parallel()

	h := New(Options{})
	h.SetAdvertised()
	require.True(t, h.Advertised())

	// A reappearing placement service means the next cutover waits for a
	// capable sidecar again.
	h.SetKubernetesPresence(true)
	assert.False(t, h.Advertised())

	h.SetAdvertised()
	h.SetKubernetesPresence(true)
	assert.True(t, h.Advertised(), "an unchanged presence keeps advertised")

	h.SetKubernetesPresence(false)
	assert.True(t, h.Advertised(), "an absence keeps advertised")

	h.SetKubernetesPresence(true)
	assert.False(t, h.Advertised())
}

func TestDetectionResetsAdvertised(t *testing.T) {
	t.Parallel()

	h := New(Options{PlacementDNSName: "dapr-placement-server"})
	resolved := true
	h.lookupHost = func(context.Context, string) ([]string, error) {
		if resolved {
			return []string{"10.0.0.1"}, nil
		}
		return nil, assert.AnError
	}

	h.refreshDetection(t.Context())
	h.SetAdvertised()
	require.True(t, h.Advertised())

	h.refreshDetection(t.Context())
	assert.True(t, h.Advertised(), "an unchanged sighting keeps advertised")

	resolved = false
	for range absenceConfirmations {
		h.refreshDetection(t.Context())
		assert.True(t, h.Advertised(), "an absence keeps advertised")
	}

	resolved = true
	h.refreshDetection(t.Context())
	assert.False(t, h.Advertised())
}

func TestDetectionSighting(t *testing.T) {
	t.Parallel()

	h := New(Options{PlacementDNSName: "dapr-placement-server"})
	resolved := false
	h.lookupHost = func(context.Context, string) ([]string, error) {
		if resolved {
			return []string{"10.0.0.1"}, nil
		}
		return nil, assert.AnError
	}

	h.refreshDetection(t.Context())
	assert.False(t, h.PlacementPresent())

	// A placement service too old to know about scheduler placement must
	// still withhold the advertisement.
	resolved = true
	h.refreshDetection(t.Context())
	assert.True(t, h.PlacementPresent())

	// One sightless refresh can be a probe running out of time or a
	// placement restart: absence needs consecutive confirmations.
	resolved = false
	for range absenceConfirmations - 1 {
		h.refreshDetection(t.Context())
		assert.True(t, h.PlacementPresent())
		assert.True(t, h.confirmingAbsence())
	}
	h.refreshDetection(t.Context())
	assert.False(t, h.PlacementPresent())
	assert.False(t, h.confirmingAbsence())

	// A sighting mid-confirmation keeps presence with no confirmation
	// pending.
	resolved = true
	h.refreshDetection(t.Context())
	require.True(t, h.PlacementPresent())
	resolved = false
	h.refreshDetection(t.Context())
	resolved = true
	h.refreshDetection(t.Context())
	assert.True(t, h.PlacementPresent())
	assert.False(t, h.confirmingAbsence())
}

func TestPendingDetectionIsPresence(t *testing.T) {
	t.Parallel()

	h := New(Options{})

	// A just-reported placement address is treated as a present placement
	// service until the refresh completes.
	h.RequestDetection(true)
	assert.True(t, h.PlacementPresent())
	assert.False(t, h.PlacementConfirmed(), "a presumption is not an observation")

	h.refreshDetection(t.Context())
	assert.False(t, h.PlacementPresent())
}

func TestPendingRemovalIsNotPresence(t *testing.T) {
	t.Parallel()

	h := New(Options{})

	// A removal can never reveal a placement service, so the in-flight
	// refresh must not withhold the leader.
	h.RequestDetection(false)
	assert.NotEqual(t, h.reqGen, h.doneGen, "a removal still refreshes")
	assert.False(t, h.PlacementPresent())

	h.refreshDetection(t.Context())
	assert.False(t, h.PlacementPresent())
}

func TestPendingAddSurvivesRemoval(t *testing.T) {
	t.Parallel()

	h := New(Options{})

	// A removal arriving while an addition is still unprobed keeps the
	// presumption until the refresh answering both completes.
	h.RequestDetection(true)
	h.RequestDetection(false)
	assert.True(t, h.PlacementPresent())

	h.refreshDetection(t.Context())
	assert.False(t, h.PlacementPresent())

	// Once answered, a later removal alone presumes nothing.
	h.RequestDetection(false)
	assert.False(t, h.PlacementPresent())
}

func TestPendingAddOutlivesStaleRefresh(t *testing.T) {
	t.Parallel()

	h := New(Options{})

	// A refresh already in flight when the addition arrives does not answer
	// it: the presumption holds until a refresh started after the request.
	startGen := h.reqGen
	h.RequestDetection(true)
	h.lock.Lock()
	h.doneGen = startGen // the stale refresh completes against the old generation
	h.lock.Unlock()
	assert.True(t, h.PlacementPresent())

	h.refreshDetection(t.Context())
	assert.False(t, h.PlacementPresent())
}

func TestPendingAddPresumptionIsBounded(t *testing.T) {
	t.Parallel()

	h := New(Options{PlacementDNSName: "dapr-placement-server"})
	changes := 0
	h.SetOnChange(func() { changes++ })
	// A client reporting one more new address while every refresh is in
	// flight keeps the generations apart for as long as it likes.
	reporting := true
	h.lookupHost = func(context.Context, string) ([]string, error) {
		if reporting {
			h.RequestDetection(true)
		}
		return nil, assert.AnError
	}

	h.RequestDetection(true)
	assert.True(t, h.PlacementPresent())

	// The presumption must still end, leaving the decision to the
	// detection, and the refresh ending it must recompute the leadership.
	for range maxPendingRefreshes - 1 {
		h.refreshDetection(t.Context())
		assert.NotEqual(t, h.reqGen, h.doneGen, "the last addition is still unanswered")
		assert.True(t, h.PlacementPresent())
	}
	changes = 0
	h.refreshDetection(t.Context())
	assert.NotEqual(t, h.reqGen, h.doneGen, "the last addition is still unanswered")
	assert.False(t, h.PlacementPresent())
	assert.False(t, h.PlacementConfirmed())
	assert.Positive(t, changes, "the presumption ending must recompute the leadership")

	// Once a refresh answers every request, a later addition presumes
	// again from the start.
	reporting = false
	h.refreshDetection(t.Context())
	h.RequestDetection(true)
	assert.True(t, h.PlacementPresent())
}

func TestKubernetesAbsenceRequestsRefresh(t *testing.T) {
	t.Parallel()

	h := New(Options{})

	h.SetKubernetesPresence(true)
	select {
	case <-h.detectCh:
		t.Fatal("presence must not request a refresh")
	default:
	}

	// The pods vanishing starts the absence confirmations right away rather
	// than on the next idle tick.
	h.SetKubernetesPresence(false)
	select {
	case <-h.detectCh:
	default:
		t.Fatal("absence must request a refresh")
	}
}

func TestPendingDetectionKeepsAdvertisement(t *testing.T) {
	t.Parallel()

	h := New(Options{})
	h.SetAdvertised()

	// A reconnecting sidecar re-reports its addresses: the in-flight
	// presumption must not withdraw the standing advertisement.
	h.RequestDetection(true)
	assert.False(t, h.PlacementPresent())

	h.refreshDetection(t.Context())
	assert.False(t, h.PlacementPresent())
}

func TestLocalCapabilities(t *testing.T) {
	t.Parallel()

	h := New(Options{})
	assert.False(t, h.AnySchedulerPlacementIncapableSidecars())
	assert.False(t, h.AnySchedulerPlacementCapableSidecars())

	h.SetLocalCapabilities(true, true)
	assert.True(t, h.AnySchedulerPlacementIncapableSidecars())
	assert.True(t, h.AnySchedulerPlacementCapableSidecars())

	h.SetLocalCapabilities(false, true)
	assert.False(t, h.AnySchedulerPlacementIncapableSidecars())
	assert.True(t, h.AnySchedulerPlacementCapableSidecars())
}

func TestReady(t *testing.T) {
	t.Parallel()

	h := New(Options{})
	assert.False(t, h.Ready(), "not ready before the first detection")

	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() { errCh <- h.Run(ctx) }()

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.True(c, h.Ready())
	}, 5e9, 1e7)

	cancel()
	require.Error(t, <-errCh)
}

func TestOnChange(t *testing.T) {
	t.Parallel()

	h := New(Options{})
	fired := 0
	h.SetOnChange(func() { fired++ })

	h.SetKubernetesPresence(true)
	h.SetKubernetesPresence(true)
	h.SetKubernetesPresence(false)
	h.SetLocalCapabilities(true, false)
	assert.Equal(t, 3, fired, "an unchanged presence does not fire")
}

func TestProbeAddressRequiresPlacementProtocol(t *testing.T) {
	t.Parallel()

	newServer := func(t *testing.T, placement bool) string {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		srv := grpc.NewServer()
		if placement {
			v1pb.RegisterPlacementServer(srv, &fakePlacementServer{})
		}
		go srv.Serve(lis)
		t.Cleanup(srv.Stop)
		return lis.Addr().String()
	}

	h := New(Options{Security: fake.New()})
	id, err := spiffeid.FromSegments(spiffeid.RequireTrustDomainFromString("public"), "ns", "default", "dapr-placement")
	require.NoError(t, err)

	assert.True(t, h.probeAddress(t.Context(), newServer(t, true), id))
	assert.False(t, h.probeAddress(t.Context(), newServer(t, false), id),
		"a gRPC server which does not speak the placement protocol is not a placement service")

	// A reachable peer which hangs on the protocol check already proved the
	// placement identity, so it counts as a sighting.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	v1pb.RegisterPlacementServer(srv, &hangingPlacementServer{})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	assert.True(t, h.probeAddress(t.Context(), lis.Addr().String(), id),
		"a slow placement service is still a placement service")
}

type hangingPlacementServer struct {
	v1pb.UnimplementedPlacementServer
}

func (h *hangingPlacementServer) ReportDaprStatus(stream v1pb.Placement_ReportDaprStatusServer) error {
	<-stream.Context().Done()
	return stream.Context().Err()
}

type fakePlacementServer struct {
	v1pb.UnimplementedPlacementServer
}

func (f *fakePlacementServer) ReportDaprStatus(stream v1pb.Placement_ReportDaprStatusServer) error {
	for {
		if _, err := stream.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func TestReadyFiresOnChange(t *testing.T) {
	t.Parallel()

	h := New(Options{Security: fake.New()})
	var fired atomic.Int64
	h.SetOnChange(func() { fired.Add(1) })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, h.Run(ctx))
	assert.True(t, h.Ready())
	assert.Positive(t, fired.Load())
}

func TestCancelledDetectionIsNotASighting(t *testing.T) {
	t.Parallel()

	h := New(Options{Security: fake.New()})
	var changes atomic.Int64
	h.SetOnChange(func() { changes.Add(1) })
	h.SetPlacementAddresses(func() []string { return []string{"127.0.0.1:1"} })
	h.RequestDetection(true)
	changes.Store(0)

	ctx, cancel := context.WithCancel(t.Context())
	// The scheduler shuts down while the probe is in flight: the probe's
	// stream fails with Canceled, which the protocol check reads as a
	// placement service.
	h.probe = func(context.Context, string, spiffeid.ID) bool {
		cancel()
		return true
	}

	h.refreshDetection(ctx)

	assert.False(t, h.PlacementConfirmed(), "a cancelled detection must not sight a placement service")
	assert.Zero(t, changes.Load(), "a cancelled detection changes nothing")
	assert.True(t, h.PlacementPresent(), "the unprobed address is still pending")

	// The same probe answer on a live context is a sighting.
	h.probe = func(context.Context, string, spiffeid.ID) bool { return true }
	h.refreshDetection(t.Context())
	assert.True(t, h.PlacementConfirmed())
}

func TestProbeReportedAddresses(t *testing.T) {
	t.Parallel()

	// unresponsive accepts connections but never answers, so a probe of the
	// address runs until its deadline.
	unresponsive := func(t *testing.T) string {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { lis.Close() })
		go func() {
			for {
				conn, aerr := lis.Accept()
				if aerr != nil {
					return
				}
				go func() {
					//nolint:errcheck
					io.Copy(io.Discard, conn)
					conn.Close()
				}()
			}
		}()
		return lis.Addr().String()
	}

	t.Run("unresponsive addresses stay absent within the budget", func(t *testing.T) {
		h := New(Options{Security: fake.New()})
		addrs := make([]string, probeConcurrency*2)
		for i := range addrs {
			addrs[i] = unresponsive(t)
		}
		h.SetPlacementAddresses(func() []string { return addrs })

		start := time.Now()
		assert.False(t, h.probeReportedAddresses(t.Context()))
		assert.Less(t, time.Since(start), probeBudget+time.Second*2)
	})

	t.Run("in-flight probes never exceed the concurrency cap", func(t *testing.T) {
		h := New(Options{Security: fake.New()})
		var inflight, peak, calls atomic.Int64
		h.probe = func(context.Context, string, spiffeid.ID) bool {
			cur := inflight.Add(1)
			for {
				old := peak.Load()
				if cur <= old || peak.CompareAndSwap(old, cur) {
					break
				}
			}
			defer inflight.Add(-1)
			calls.Add(1)
			time.Sleep(time.Millisecond * 20)
			return false
		}

		addrs := make([]string, probeConcurrency*3)
		for i := range addrs {
			addrs[i] = "127.0.0.1:1"
		}
		h.SetPlacementAddresses(func() []string { return addrs })

		assert.False(t, h.probeReportedAddresses(t.Context()))
		assert.Equal(t, int64(len(addrs)), calls.Load())
		assert.LessOrEqual(t, peak.Load(), int64(probeConcurrency))
	})

	t.Run("one placement service among unresponsive addresses is found before the budget", func(t *testing.T) {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		srv := grpc.NewServer()
		v1pb.RegisterPlacementServer(srv, &fakePlacementServer{})
		go srv.Serve(lis)
		t.Cleanup(srv.Stop)

		h := New(Options{Security: fake.New()})
		addrs := []string{unresponsive(t), unresponsive(t), unresponsive(t), lis.Addr().String()}
		h.SetPlacementAddresses(func() []string { return addrs })

		start := time.Now()
		assert.True(t, h.probeReportedAddresses(t.Context()))
		assert.Less(t, time.Since(start), probeBudget)
	})

	t.Run("nil source is absent", func(t *testing.T) {
		h := New(Options{Security: fake.New()})
		assert.False(t, h.probeReportedAddresses(t.Context()))
	})
}
