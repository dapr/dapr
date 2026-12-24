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
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	grpcRetry "github.com/grpc-ecosystem/go-grpc-middleware/retry"
	"github.com/spf13/cast"
	"go.opencensus.io/stats/view"
	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/dapr/dapr/pkg/actors/reserved"
	configapi "github.com/dapr/dapr/pkg/apis/configuration/v1alpha1"
	"github.com/dapr/dapr/pkg/buildinfo"
	env "github.com/dapr/dapr/pkg/config/env"
	operatorv1pb "github.com/dapr/dapr/pkg/proto/operator/v1"
	"github.com/dapr/dapr/utils"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/kit/logger"
)

// Feature Flags section

type Feature string

const (
	// Enables support for setting TTL on Actor state keys.
	ActorStateTTL Feature = "ActorStateTTL"

	// Enables support for hot reloading of Daprd Components.
	HotReload Feature = "HotReload"

	// Enables feature to support workflows in a clustered deployment.
	WorkflowsClusteredDeployment Feature = "WorkflowsClusteredDeployment"

	// Enables a feature to make activities send their results to workflow when
	// the workflow is running on a different application. Useful when using
	// cross app workflows. Ensures that activities are not retried forever if
	// the workflow app is not available, and instead queues the result for when
	// the workflow app is back online. Strongly recommended to always be enabled
	// if using the same Dapr version on all daprds. Enabled by default.
	WorkflowsRemoteActivityReminder Feature = "WorkflowsRemoteActivityReminder"

	// WorkflowHistorySigning enables cryptographic signing of workflow
	// history. When enabled and mTLS is active, each workflow execution's
	// history events are signed using the app's X.509 SVID identity,
	// creating a verifiable chain of signatures. Disabled by default.
	WorkflowHistorySigning Feature = "WorkflowHistorySigning"

	// WorkflowsFastPath enables the workflow scheduler fast-path stack:
	// wake-ups drive eagerly on the arming host instead of creating a
	// per-event scheduler reminder (durability moves to a per-instance
	// repeating janitor backstop plus on-failure escalation to the durable
	// per-event reminder; delayed starts keep their scheduler due time);
	// activities certified by that janitor run locally without their
	// run-activity reminder, with crash recovery via janitor re-dispatch;
	// and sender-retried completion events fold straight into the next
	// turn's single state commit, acked only after that commit, with the
	// sender's retry as the durability (external raised events keep the
	// durable inbox path). Each leg removes scheduler job commits and
	// trigger round trips from the workflow hot path. At-least-once
	// execution is unchanged throughout. With scheduler-enforced workflow
	// concurrency limits configured the fast path disables itself: the
	// limits gate per job delivery, which local drives bypass. Preview
	// feature; disabled by default.
	WorkflowsFastPath Feature = "WorkflowsFastPath"

	// WorkflowsStagedOperations accepts workflow operations while no daprd of
	// the app has a workflow worker connected (or an in-process executor).
	// Starts, raised events, terminate, suspend, resume and rerun are staged:
	// daprd saves them, with their usual synchronous errors, and they run
	// once a worker connects. Status queries and purges complete at once.
	// Without it they block or fail with no address. To stage them, a daprd
	// with an executor registers the executor actor type as well, which
	// tells the app's other daprds that one exists; once none has for a few
	// seconds, every daprd of the app hosts the workflow actor types itself,
	// as a fallback host, and a daprd whose last worker leaves keeps hosting
	// them as one. A fallback host runs no workflow code: it
	// does not advertise the types to the scheduler for reminder delivery,
	// so the reminders its actors arm fire once a daprd with an executor
	// exists, and it gives the types up once one has existed for a short
	// while. No control plane change is needed. Enable it only once every
	// daprd of the app runs a version which knows it: an older daprd with a
	// worker does not register the executor actor type, so a daprd with the
	// flag and no worker would take a share of the app's instances it cannot
	// run. Every daprd with the flag and an actor runtime hosts the types
	// while no worker exists, so set it in the Configuration of the apps
	// which run workflows rather than of every app. Preview feature;
	// disabled by default.
	WorkflowsStagedOperations Feature = "WorkflowsStagedOperations"

	// PubsubDeadLetterErrorDetails enables attaching app-returned error
	// details when republishing a message to a dead-letter topic. When
	// enabled, subscriptions must also set metadata
	// deadLetterErrorDetails=true. Structured CloudEvents receive an
	// errordetails extension; binary CloudEvents use ce_errordetails
	// metadata; raw / non-CloudEvent payloads use an errordetails
	// metadata/header value (printable ASCII via strconv.QuoteToASCII,
	// without the outer quotes, so decode with
	// strconv.Unquote("\"" + v + "\"")). Subscription max length is capped
	// at 64 KiB (default 1024); metadata/header paths are further capped
	// at 4 KiB. Preview feature; disabled by default.
	PubsubDeadLetterErrorDetails Feature = "PubsubDeadLetterErrorDetails"
)

// end feature flags section

const (
	operatorCallTimeout = time.Second * 5
	operatorMaxRetries  = 100
	AllowAccess         = "allow"
	DenyAccess          = "deny"
	DefaultTrustDomain  = "public"
	DefaultNamespace    = "default"
	ActionPolicyApp     = "app"
	ActionPolicyGlobal  = "global"
)

var defaultFeatures = map[Feature]bool{
	HotReload:                       true,
	WorkflowsRemoteActivityReminder: true,
}

// Configuration is an internal (and duplicate) representation of Dapr's Configuration CRD.
//
//nolint:recvcheck
type Configuration struct {
	metav1.TypeMeta `json:",inline" yaml:",inline"`
	// See https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#metadata
	metav1.ObjectMeta `json:"metadata,omitzero" yaml:"metadata,omitempty"`
	// See https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#spec-and-status
	Spec ConfigurationSpec `json:"spec" yaml:"spec"`

	// Internal fields
	featuresEnabled map[Feature]struct{}
}

// AccessControlList is an in-memory access control list config for fast lookup.
type AccessControlList struct {
	DefaultAction string
	TrustDomain   string
	PolicySpec    map[string]AccessControlListPolicySpec
}

// AccessControlListPolicySpec is an in-memory access control list config per app for fast lookup.
type AccessControlListPolicySpec struct {
	AppName             string
	DefaultAction       string
	TrustDomain         string
	Namespace           string
	AppOperationActions *Trie
}

// AccessControlListOperationAction is an in-memory access control list config per operation for fast lookup.
type AccessControlListOperationAction struct {
	VerbAction      map[string]string
	OperationName   string
	OperationAction string
}

type ConfigurationSpec struct {
	HTTPPipelineSpec    *PipelineSpec       `json:"httpPipeline,omitempty"    yaml:"httpPipeline,omitempty"`
	AppHTTPPipelineSpec *PipelineSpec       `json:"appHttpPipeline,omitempty" yaml:"appHttpPipeline,omitempty"`
	TracingSpec         *TracingSpec        `json:"tracing,omitempty"         yaml:"tracing,omitempty"`
	MTLSSpec            *MTLSSpec           `json:"mtls,omitempty"            yaml:"mtls,omitempty"`
	MetricSpec          *MetricSpec         `json:"metric,omitempty"          yaml:"metric,omitempty"`
	MetricsSpec         *MetricSpec         `json:"metrics,omitempty"         yaml:"metrics,omitempty"`
	Secrets             *SecretsSpec        `json:"secrets,omitempty"         yaml:"secrets,omitempty"`
	AccessControlSpec   *AccessControlSpec  `json:"accessControl,omitempty"   yaml:"accessControl,omitempty"`
	NameResolutionSpec  *NameResolutionSpec `json:"nameResolution,omitempty"  yaml:"nameResolution,omitempty"`
	Features            []FeatureSpec       `json:"features,omitempty"        yaml:"features,omitempty"`
	APISpec             *APISpec            `json:"api,omitempty"             yaml:"api,omitempty"`
	ComponentsSpec      *ComponentsSpec     `json:"components,omitempty"      yaml:"components,omitempty"`
	LoggingSpec         *LoggingSpec        `json:"logging,omitempty"         yaml:"logging,omitempty"`
	WasmSpec            *WasmSpec           `json:"wasm,omitempty"            yaml:"wasm,omitempty"`
	WorkflowSpec        *WorkflowSpec       `json:"workflow,omitempty"        yaml:"workflow,omitempty"`
	ActorsSpec          *ActorsSpec         `json:"actors,omitempty"          yaml:"actors,omitempty"`
}

// ActorsSpec defines the configuration for Dapr actors.
type ActorsSpec struct {
	// StateStores binds actor types to state stores other than the default
	// actor state store. A bound actor type uses only its bound store and
	// never falls back to the default one.
	StateStores []ActorStateStoreBinding `json:"stateStores,omitempty" yaml:"stateStores,omitempty"`
}

// ActorStateStoreBinding binds a set of actor types to one state store.
type ActorStateStoreBinding struct {
	// Name is the name of the state store component.
	Name string `json:"name" yaml:"name"`
	// ActorTypes are the actor types whose state is kept in this store.
	ActorTypes []string `json:"actorTypes" yaml:"actorTypes"`
}

// Validate returns every violation of the actor state store binding rules:
// each binding names a store and at least one non-empty actor type, an actor
// type is bound to at most one store, and internal actor types (dapr.internal
// and dapr.internal.*) cannot be bound.
func (a *ActorsSpec) Validate() error {
	if a == nil {
		return nil
	}

	var errs []error
	storeByType := make(map[string]string)
	for i, binding := range a.StateStores {
		errs = append(errs, binding.validate(i, storeByType)...)
	}
	return errors.Join(errs...)
}

// validate returns the violations of the binding at index idx. It records the
// binding's actor types in storeByType, which holds the store each actor type
// was bound to by the earlier bindings, to report an actor type bound to more
// than one store.
func (b ActorStateStoreBinding) validate(idx int, storeByType map[string]string) []error {
	var errs []error
	if b.Name == "" {
		errs = append(errs, fmt.Errorf("spec.actors.stateStores[%d]: name is required", idx))
	}
	if len(b.ActorTypes) == 0 {
		errs = append(errs, fmt.Errorf("spec.actors.stateStores[%d] (%q): actorTypes is required", idx, b.Name))
	}

	seen := make(map[string]struct{}, len(b.ActorTypes))
	for _, actorType := range b.ActorTypes {
		if actorType == "" {
			errs = append(errs, fmt.Errorf("spec.actors.stateStores[%d] (%q): actor type must not be empty", idx, b.Name))
			continue
		}
		if reserved.IsInternalActorType(actorType) {
			errs = append(errs, fmt.Errorf("spec.actors.stateStores[%d] (%q): actor type %q is reserved for Dapr internal actors", idx, b.Name, actorType))
		}
		if _, ok := seen[actorType]; ok {
			errs = append(errs, fmt.Errorf("spec.actors.stateStores[%d] (%q): actor type %q is listed more than once", idx, b.Name, actorType))
			continue
		}
		seen[actorType] = struct{}{}

		if store, ok := storeByType[actorType]; ok && store != b.Name {
			errs = append(errs, fmt.Errorf("spec.actors.stateStores: actor type %q is bound to more than one state store: %q and %q", actorType, store, b.Name))
			continue
		}
		storeByType[actorType] = b.Name
	}
	return errs
}

// StateStoreByActorType returns the name of the state store bound to each
// actor type. The map is a fresh copy owned by the caller, and is empty when
// the spec is nil or has no bindings. It assumes the spec is valid: if an
// actor type appeared in more than one binding, the last one would win.
func (a *ActorsSpec) StateStoreByActorType() map[string]string {
	if a == nil {
		return map[string]string{}
	}

	var n int
	for _, binding := range a.StateStores {
		n += len(binding.ActorTypes)
	}

	stores := make(map[string]string, n)
	for _, binding := range a.StateStores {
		for _, actorType := range binding.ActorTypes {
			stores[actorType] = binding.Name
		}
	}
	return stores
}

// WorkflowSpec defines the configuration for Dapr workflows.
type WorkflowSpec struct {
	// maxConcurrentWorkflowInvocations is the maximum number of concurrent workflow invocations that can be scheduled by a single Dapr instance.
	// Attempted invocations beyond this will be queued until the number of concurrent invocations drops below this value.
	// If omitted, no maximum will be enforced.
	MaxConcurrentWorkflowInvocations int32 `json:"maxConcurrentWorkflowInvocations,omitempty" yaml:"maxConcurrentWorkflowInvocations,omitempty"`
	// maxConcurrentActivityInvocations is the maximum number of concurrent activities that can be processed by a single Dapr instance.
	// Attempted invocations beyond this will be queued until the number of concurrent invocations drops below this value.
	// If omitted, no maximum will be enforced.
	MaxConcurrentActivityInvocations int32 `json:"maxConcurrentActivityInvocations,omitempty" yaml:"maxConcurrentActivityInvocations,omitempty"`

	// globalMaxConcurrentWorkflowInvocations is the maximum number of concurrent
	// workflow invocations across all replicas, enforced by the scheduler.
	// If omitted, no global maximum will be enforced.
	GlobalMaxConcurrentWorkflowInvocations *int32 `json:"globalMaxConcurrentWorkflowInvocations,omitempty" yaml:"globalMaxConcurrentWorkflowInvocations,omitempty"`
	// globalMaxConcurrentActivityInvocations is the maximum number of concurrent
	// activity invocations across all replicas, enforced by the scheduler.
	// If omitted, no global maximum will be enforced.
	GlobalMaxConcurrentActivityInvocations *int32 `json:"globalMaxConcurrentActivityInvocations,omitempty" yaml:"globalMaxConcurrentActivityInvocations,omitempty"`

	// activityDispatchMode is the application-wide activity dispatch mode:
	// "hashed" or "pull"; nil means "hashed". See ActivityDispatchPull. The
	// slots offered to the scheduler are MaxConcurrentActivityInvocations less
	// every activity the replica runs, pull or hashed.
	ActivityDispatchMode *string `json:"activityDispatchMode,omitempty" yaml:"activityDispatchMode,omitempty"`

	// Per-workflow-name concurrency limits enforced globally by the scheduler.
	WorkflowConcurrencyLimits []NamedConcurrencyLimit `json:"workflowConcurrencyLimits,omitempty" yaml:"workflowConcurrencyLimits,omitempty"`
	// Per-activity-name concurrency limits enforced globally by the scheduler,
	// plus optional per-name dispatch mode overrides.
	ActivityConcurrencyLimits []ActivityConcurrencyLimit `json:"activityConcurrencyLimits,omitempty" yaml:"activityConcurrencyLimits,omitempty"`

	// Priority orders waiting activities under pull dispatch, and waiting
	// workflow turns on the owning sidecar in any dispatch mode when
	// maxConcurrentWorkflowInvocations is set. Turns held by
	// globalMaxConcurrentWorkflowInvocations or workflowConcurrencyLimits run in
	// arrival order.
	Priority *WorkflowPriority `json:"priority,omitempty" yaml:"priority,omitempty"`

	// StateRetentionPolicy defines the retention configuration for workflow
	// state once a workflow reaches a terminal state. If not set, workflow
	// instances will not be automatically purged.
	StateRetentionPolicy *WorkflowStateRetentionPolicy `json:"stateRetentionPolicy,omitempty" yaml:"stateRetentionPolicy,omitempty"`

	// StateStore is the name of the state store which holds the state of the
	// app's workflow actor types: the workflow, activity, executor and
	// retentioner actors. They are bound to it together, as an actor type is
	// bound by spec.actors.stateStores, and never fall back to the default
	// actor state store. If omitted, they use the default actor state store.
	// Setting or changing it does not migrate state. The state of the workflows
	// started with another store stays in that store, where daprd no longer
	// reads, lists, purges or cleans it up, so those workflows are not found
	// and do not continue. Set or change it only when the app has no workflows
	// in progress, and to the same value on every replica of the app.
	StateStore string `json:"stateStore,omitempty" yaml:"stateStore,omitempty"`
}

// WorkflowPriority is the priority block of spec.workflow.
type WorkflowPriority struct {
	Default    *PriorityValues       `json:"default,omitempty"    yaml:"default,omitempty"`
	Workflows  []NamedPriorityValues `json:"workflows,omitempty"  yaml:"workflows,omitempty"`
	Activities []NamedPriorityValues `json:"activities,omitempty" yaml:"activities,omitempty"`
}

// PriorityValues is a priority level and a fairness weight, either optional.
type PriorityValues struct {
	PriorityLevel  *string `json:"priorityLevel,omitempty"  yaml:"priorityLevel,omitempty"`
	FairnessWeight *uint32 `json:"fairnessWeight,omitempty" yaml:"fairnessWeight,omitempty"`
}

// NamedPriorityValues is the PriorityValues of one workflow or activity name.
type NamedPriorityValues struct {
	Name           *string `json:"name"                     yaml:"name"`
	PriorityLevel  *string `json:"priorityLevel,omitempty"  yaml:"priorityLevel,omitempty"`
	FairnessWeight *uint32 `json:"fairnessWeight,omitempty" yaml:"fairnessWeight,omitempty"`
}

const (
	PriorityLevelCritical   = "critical"
	PriorityLevelHigh       = "high"
	PriorityLevelNormal     = "normal"
	PriorityLevelLow        = "low"
	PriorityLevelBackground = "background"

	MinFairnessWeight = 1
	MaxFairnessWeight = 1000
)

// PriorityLevels is every accepted level name, highest first.
var PriorityLevels = []string{PriorityLevelCritical, PriorityLevelHigh, PriorityLevelNormal, PriorityLevelLow, PriorityLevelBackground}

// NamedConcurrencyLimit defines a per-name concurrency limit.
type NamedConcurrencyLimit struct {
	Name          *string `json:"name"          yaml:"name"`
	MaxConcurrent *int32  `json:"maxConcurrent" yaml:"maxConcurrent"`
}

// ActivityConcurrencyLimit defines per-activity-name settings. MaxConcurrent
// is the global (cross-replica) limit; DispatchMode overrides the
// application's ActivityDispatchMode for this name, nil inherits it.
type ActivityConcurrencyLimit struct {
	Name          *string `json:"name"                   yaml:"name"`
	MaxConcurrent *int32  `json:"maxConcurrent"          yaml:"maxConcurrent"`
	DispatchMode  *string `json:"dispatchMode,omitempty" yaml:"dispatchMode,omitempty"`
}

const (
	// ActivityDispatchModeHashed runs each activity on the replica its actor ID
	// hashes to. This is the default.
	ActivityDispatchModeHashed = "hashed"
	// ActivityDispatchModePull lets the scheduler deliver each activity to any
	// replica with a free slot, where MaxConcurrentActivityInvocations is the
	// per-replica slot count.
	ActivityDispatchModePull = "pull"
)

// WorkflowStateRetentionPolicy defines the retention policy of workflow state
// for workflow instances once they reaches a specific or any terminal state.
// If not set, workflow instances will not be automatically purged. If a
// specific and any terminal state are both set, the specific terminal state
// takes precedence. Accepts duration strings, e.g. "72h" or "30m", including
// immediate values "0s".
type WorkflowStateRetentionPolicy struct {
	// AnyTerminal is the TTL for purging workflow instances that reach any
	// terminal state.
	AnyTerminal *time.Duration `json:"anyTerminal,omitempty" yaml:"anyTerminal,omitempty"`

	// Completed is the TTL for purging workflow instances that reach the
	// Completed terminal state.
	Completed *time.Duration `json:"completed,omitempty" yaml:"completed,omitempty"`

	// Failed is the TTL for purging workflow instances that reach the Failed
	// terminal state.
	Failed *time.Duration `json:"failed,omitempty" yaml:"failed,omitempty"`

	// Terminated is the TTL for purging workflow instances that reach the
	// Terminated terminal state.
	Terminated *time.Duration `json:"terminated,omitempty" yaml:"terminated,omitempty"`

	// Workflows overrides the TTLs for specific workflow names. A matching
	// entry is consulted first (its specific terminal state, then its
	// anyTerminal); any TTL it leaves unset falls back to the app-wide values.
	Workflows []NamedWorkflowStateRetentionPolicy `json:"workflows,omitempty" yaml:"workflows,omitempty"`
}

// NamedWorkflowStateRetentionPolicy defines the retention TTLs for instances
// of a single workflow name.
type NamedWorkflowStateRetentionPolicy struct {
	Name string `json:"name" yaml:"name"`
	// RetainForever exempts the workflow from every retention duration.
	RetainForever bool           `json:"retainForever,omitempty" yaml:"retainForever,omitempty"`
	AnyTerminal   *time.Duration `json:"anyTerminal,omitempty"   yaml:"anyTerminal,omitempty"`
	Completed     *time.Duration `json:"completed,omitempty"     yaml:"completed,omitempty"`
	Failed        *time.Duration `json:"failed,omitempty"        yaml:"failed,omitempty"`
	Terminated    *time.Duration `json:"terminated,omitempty"    yaml:"terminated,omitempty"`
}

// Workflow returns the entry for a workflow name, or nil when it has none.
func (p *WorkflowStateRetentionPolicy) Workflow(name string) *NamedWorkflowStateRetentionPolicy {
	if p == nil {
		return nil
	}
	for i := range p.Workflows {
		if p.Workflows[i].Name == name {
			return &p.Workflows[i]
		}
	}
	return nil
}

// Policy returns the entry's TTLs as a policy, or nil for a nil entry.
func (w *NamedWorkflowStateRetentionPolicy) Policy() *WorkflowStateRetentionPolicy {
	if w == nil {
		return nil
	}
	return &WorkflowStateRetentionPolicy{
		AnyTerminal: w.AnyTerminal,
		Completed:   w.Completed,
		Failed:      w.Failed,
		Terminated:  w.Terminated,
	}
}

// UnmarshalJSON handles the Kubernetes CRD JSON format sent by the operator,
// where durations are encoded as metav1.Duration strings (for example, "1s" or
// "168h"). Standalone configuration files parsed via YAML use the YAML
// unmarshaling path instead, which handles Go duration strings natively.
func (p *WorkflowStateRetentionPolicy) UnmarshalJSON(data []byte) error {
	var crd configapi.WorkflowStateRetentionPolicy
	if err := json.Unmarshal(data, &crd); err != nil {
		return err
	}

	p.AnyTerminal = durationPtr(crd.AnyTerminal)
	p.Completed = durationPtr(crd.Completed)
	p.Failed = durationPtr(crd.Failed)
	p.Terminated = durationPtr(crd.Terminated)
	p.Workflows = nil
	for _, w := range crd.Workflows {
		p.Workflows = append(p.Workflows, NamedWorkflowStateRetentionPolicy{
			Name:          w.Name,
			RetainForever: w.RetainForever,
			AnyTerminal:   durationPtr(w.AnyTerminal),
			Completed:     durationPtr(w.Completed),
			Failed:        durationPtr(w.Failed),
			Terminated:    durationPtr(w.Terminated),
		})
	}

	return nil
}

// GetStateStore returns the name of the state store bound to the workflow
// actor types, or "" if they use the default actor state store.
func (w *WorkflowSpec) GetStateStore() string {
	if w == nil {
		return ""
	}
	return w.StateStore
}

func durationPtr(d *metav1.Duration) *time.Duration {
	if d == nil {
		return nil
	}
	return &d.Duration
}

func (w *WorkflowSpec) GetMaxConcurrentWorkflowInvocations() *int32 {
	if w == nil || w.MaxConcurrentWorkflowInvocations <= 0 {
		return nil
	}
	return new(w.MaxConcurrentWorkflowInvocations)
}

func (w *WorkflowSpec) GetMaxConcurrentActivityInvocations() *int32 {
	if w == nil || w.MaxConcurrentActivityInvocations <= 0 {
		return nil
	}
	return new(w.MaxConcurrentActivityInvocations)
}

func (w *WorkflowSpec) GetGlobalMaxConcurrentWorkflowInvocations() *int32 {
	if w == nil || w.GlobalMaxConcurrentWorkflowInvocations == nil || *w.GlobalMaxConcurrentWorkflowInvocations <= 0 {
		return nil
	}
	return w.GlobalMaxConcurrentWorkflowInvocations
}

func (w *WorkflowSpec) GetGlobalMaxConcurrentActivityInvocations() *int32 {
	if w == nil || w.GlobalMaxConcurrentActivityInvocations == nil || *w.GlobalMaxConcurrentActivityInvocations <= 0 {
		return nil
	}
	return w.GlobalMaxConcurrentActivityInvocations
}

// HasSchedulerConcurrencyLimits reports whether any scheduler-enforced
// concurrency limit is configured (global caps or per-name lists); the
// worker-enforced per-host caps are excluded.
func (w *WorkflowSpec) HasSchedulerConcurrencyLimits() bool {
	if w == nil {
		return false
	}
	if w.GetGlobalMaxConcurrentWorkflowInvocations() != nil ||
		w.GetGlobalMaxConcurrentActivityInvocations() != nil {
		return true
	}
	// Only entries the scheduler actually enforces count (mirrors
	// cluster.buildConcurrencyLimits).
	for _, l := range w.WorkflowConcurrencyLimits {
		if l.Name != nil && l.MaxConcurrent != nil && *l.MaxConcurrent > 0 {
			return true
		}
	}
	for _, l := range w.ActivityConcurrencyLimits {
		if l.Name != nil && l.MaxConcurrent != nil && *l.MaxConcurrent > 0 {
			return true
		}
	}
	return false
}

// ActivityDispatchPull reports whether activities with the given name are
// pull-dispatched: a per-name entry with a DispatchMode wins, otherwise the
// application-wide ActivityDispatchMode applies.
func (w *WorkflowSpec) ActivityDispatchPull(name string) bool {
	if w == nil {
		return false
	}
	for _, l := range w.ActivityConcurrencyLimits {
		if l.Name != nil && *l.Name == name && l.DispatchMode != nil {
			return isPull(l.DispatchMode)
		}
	}
	return isPull(w.ActivityDispatchMode)
}

func isPull(mode *string) bool {
	return mode != nil && *mode == ActivityDispatchModePull
}

// HasPullActivityDispatch reports whether any activity of this application is
// pull-dispatched, either through the application-wide mode or a per-name
// override.
func (w *WorkflowSpec) HasPullActivityDispatch() bool {
	if w == nil {
		return false
	}
	if isPull(w.ActivityDispatchMode) {
		return true
	}
	for _, l := range w.ActivityConcurrencyLimits {
		if l.Name != nil && isPull(l.DispatchMode) {
			return true
		}
	}
	return false
}

// validateWorkflowSpec rejects dispatch settings the runtime cannot honour.
func (c *Configuration) validateWorkflowSpec() error {
	w := c.Spec.WorkflowSpec
	if w == nil {
		return nil
	}

	validMode := func(mode *string) bool {
		return mode == nil || *mode == ActivityDispatchModeHashed || *mode == ActivityDispatchModePull
	}
	if !validMode(w.ActivityDispatchMode) {
		return fmt.Errorf("invalid workflow activityDispatchMode %q: must be %q or %q", *w.ActivityDispatchMode, ActivityDispatchModeHashed, ActivityDispatchModePull)
	}

	// A name may repeat as before (the last limit wins), but not once a
	// dispatchMode makes the entries disagree on how it is dispatched.
	seen := make(map[string]bool, len(w.ActivityConcurrencyLimits))
	for _, l := range w.ActivityConcurrencyLimits {
		if !validMode(l.DispatchMode) {
			return fmt.Errorf("invalid dispatchMode %q in workflow activityConcurrencyLimits: must be %q or %q", *l.DispatchMode, ActivityDispatchModeHashed, ActivityDispatchModePull)
		}
		if l.Name == nil {
			if l.DispatchMode != nil {
				return fmt.Errorf("dispatchMode %q in workflow activityConcurrencyLimits requires a name", *l.DispatchMode)
			}
			continue
		}
		if hadMode, ok := seen[*l.Name]; ok && (hadMode || l.DispatchMode != nil) {
			return fmt.Errorf("duplicate activity name %q with a dispatchMode in workflow activityConcurrencyLimits", *l.Name)
		}
		seen[*l.Name] = seen[*l.Name] || l.DispatchMode != nil
	}

	// Pull dispatch is only work-conserving when each replica advertises a slot
	// count; without one the scheduler would deliver everything on arrival.
	if w.HasPullActivityDispatch() && w.GetMaxConcurrentActivityInvocations() == nil {
		return errors.New("workflow activity dispatchMode pull requires maxConcurrentActivityInvocations to be set to a positive value: it is the number of activity slots each sidecar offers to the scheduler")
	}

	if w.StateRetentionPolicy != nil {
		// A negative TTL would schedule the purge reminder in the past, so
		// the state is deleted as soon as the workflow terminates. Zero is
		// the documented way to purge immediately.
		for field, ttl := range map[string]*time.Duration{
			"anyTerminal": w.StateRetentionPolicy.AnyTerminal,
			"completed":   w.StateRetentionPolicy.Completed,
			"failed":      w.StateRetentionPolicy.Failed,
			"terminated":  w.StateRetentionPolicy.Terminated,
		} {
			if ttl != nil && *ttl < 0 {
				return fmt.Errorf("workflow stateRetentionPolicy %s must not be negative", field)
			}
		}
		names := make(map[string]bool, len(w.StateRetentionPolicy.Workflows))
		for _, r := range w.StateRetentionPolicy.Workflows {
			if r.Name == "" {
				return errors.New("workflow stateRetentionPolicy.workflows entries require a name")
			}
			if names[r.Name] {
				return fmt.Errorf("duplicate workflow name %q in workflow stateRetentionPolicy.workflows", r.Name)
			}
			hasTTL := r.AnyTerminal != nil || r.Completed != nil || r.Failed != nil || r.Terminated != nil
			if r.RetainForever && hasTTL {
				return fmt.Errorf("workflow name %q in workflow stateRetentionPolicy.workflows sets both retainForever and a retention duration", r.Name)
			}
			if !r.RetainForever && !hasTTL {
				return fmt.Errorf("workflow name %q in workflow stateRetentionPolicy.workflows sets neither retainForever nor a retention duration", r.Name)
			}
			for field, ttl := range map[string]*time.Duration{
				"anyTerminal": r.AnyTerminal,
				"completed":   r.Completed,
				"failed":      r.Failed,
				"terminated":  r.Terminated,
			} {
				if ttl != nil && *ttl < 0 {
					return fmt.Errorf("workflow name %q in workflow stateRetentionPolicy.workflows %s must not be negative", r.Name, field)
				}
			}
			names[r.Name] = true
		}
	}

	return w.Priority.validate()
}

func (p *WorkflowPriority) validate() error {
	if p == nil {
		return nil
	}
	if p.Default != nil {
		if err := validatePriorityValues("workflow priority default", p.Default.PriorityLevel, p.Default.FairnessWeight); err != nil {
			return err
		}
	}
	for list, entries := range map[string][]NamedPriorityValues{"workflows": p.Workflows, "activities": p.Activities} {
		seen := make(map[string]bool, len(entries))
		for _, e := range entries {
			if e.Name == nil || *e.Name == "" {
				return fmt.Errorf("workflow priority %s entry requires a name", list)
			}
			if seen[*e.Name] {
				return fmt.Errorf("duplicate name %q in workflow priority %s", *e.Name, list)
			}
			seen[*e.Name] = true
			if err := validatePriorityValues(fmt.Sprintf("workflow priority %s entry %q", list, *e.Name), e.PriorityLevel, e.FairnessWeight); err != nil {
				return err
			}
		}
	}
	return nil
}

// IsPriorityLevel reports whether level is exactly one of PriorityLevels. The
// match is case sensitive, as the CRD enum is.
func IsPriorityLevel(level string) bool {
	return slices.Contains(PriorityLevels, level)
}

// priorityLevelEnums pairs each level name with its durabletask value.
var priorityLevelEnums = map[string]protos.PriorityLevel{
	PriorityLevelCritical:   protos.PriorityLevel_PRIORITY_LEVEL_CRITICAL,
	PriorityLevelHigh:       protos.PriorityLevel_PRIORITY_LEVEL_HIGH,
	PriorityLevelNormal:     protos.PriorityLevel_PRIORITY_LEVEL_NORMAL,
	PriorityLevelLow:        protos.PriorityLevel_PRIORITY_LEVEL_LOW,
	PriorityLevelBackground: protos.PriorityLevel_PRIORITY_LEVEL_BACKGROUND,
}

// PriorityLevelOf returns the name of a durabletask level, and false when it
// is unspecified or not one the runtime knows.
func PriorityLevelOf(level protos.PriorityLevel) (string, bool) {
	for name, l := range priorityLevelEnums {
		if l == level {
			return name, true
		}
	}
	return "", false
}

// PriorityLevelEnum returns the durabletask level for a name, unspecified
// when the name is not one of PriorityLevels.
func PriorityLevelEnum(name string) protos.PriorityLevel {
	return priorityLevelEnums[name]
}

func validatePriorityValues(where string, level *string, weight *uint32) error {
	if level != nil {
		if !IsPriorityLevel(*level) {
			return fmt.Errorf("invalid priorityLevel %q in %s: must be one of %s", *level, where, strings.Join(PriorityLevels, ", "))
		}
	}
	if weight != nil && (*weight < MinFairnessWeight || *weight > MaxFairnessWeight) {
		return fmt.Errorf("invalid fairnessWeight %d in %s: must be between %d and %d", *weight, where, MinFairnessWeight, MaxFairnessWeight)
	}
	return nil
}

// ActivitySentPriority is the activity's entry, else its workflow's entry,
// else the workflow's start value. The receiving app applies its own default.
func (w *WorkflowSpec) ActivitySentPriority(workflowName, activityName, startLevel string, startWeight uint32) (string, uint32) {
	return w.resolvePriority(activityName, workflowName, startLevel, startWeight, false)
}

// WorkflowPriority is the workflow's entry, else its start value, else the default.
func (w *WorkflowSpec) WorkflowPriority(workflowName, startLevel string, startWeight uint32) (string, uint32) {
	return w.resolvePriority("", workflowName, startLevel, startWeight, true)
}

// WorkflowSentPriority is the workflow's entry, else its start value, without
// the default.
func (w *WorkflowSpec) WorkflowSentPriority(workflowName, startLevel string, startWeight uint32) (string, uint32) {
	return w.resolvePriority("", workflowName, startLevel, startWeight, false)
}

// ActivityReceivedPriority is the activity's entry, else what the caller sent,
// else the default.
func (w *WorkflowSpec) ActivityReceivedPriority(activityName, sentLevel string, sentWeight uint32) (string, uint32) {
	return w.resolvePriority(activityName, "", sentLevel, sentWeight, true)
}

func (w *WorkflowSpec) resolvePriority(activityName, workflowName, startLevel string, startWeight uint32, withDefault bool) (level string, weight uint32) {
	take := func(l *string, wt *uint32) {
		if level == "" && l != nil {
			level = *l
		}
		if weight == 0 && wt != nil {
			weight = *wt
		}
	}
	var p *WorkflowPriority
	if w != nil {
		p = w.Priority
	}
	if p != nil && activityName != "" {
		if e := findPriority(p.Activities, activityName); e != nil {
			take(e.PriorityLevel, e.FairnessWeight)
		}
	}
	if p != nil && workflowName != "" {
		if e := findPriority(p.Workflows, workflowName); e != nil {
			take(e.PriorityLevel, e.FairnessWeight)
		}
	}
	if !IsPriorityLevel(startLevel) {
		startLevel = ""
	}
	if startWeight > MaxFairnessWeight {
		startWeight = 0
	}
	take(&startLevel, &startWeight)
	if withDefault && p != nil && p.Default != nil {
		take(p.Default.PriorityLevel, p.Default.FairnessWeight)
	}
	return level, weight
}

func findPriority(entries []NamedPriorityValues, name string) *NamedPriorityValues {
	for i := range entries {
		if entries[i].Name != nil && *entries[i].Name == name {
			return &entries[i]
		}
	}
	return nil
}

type SecretsSpec struct {
	Scopes []SecretsScope `json:"scopes,omitempty"`
}

// SecretsScope defines the scope for secrets.
type SecretsScope struct {
	DefaultAccess  string   `json:"defaultAccess,omitempty"  yaml:"defaultAccess,omitempty"`
	StoreName      string   `json:"storeName,omitempty"      yaml:"storeName,omitempty"`
	AllowedSecrets []string `json:"allowedSecrets,omitempty" yaml:"allowedSecrets,omitempty"`
	DeniedSecrets  []string `json:"deniedSecrets,omitempty"  yaml:"deniedSecrets,omitempty"`
}

type PipelineSpec struct {
	Handlers []HandlerSpec `json:"handlers,omitempty" yaml:"handlers,omitempty"`
}

// APISpec describes the configuration for Dapr APIs.
type APISpec struct {
	// List of allowed APIs. Can be used in conjunction with denied.
	Allowed APIAccessRules `json:"allowed,omitempty"`
	// List of denied APIs. Can be used in conjunction with allowed.
	Denied APIAccessRules `json:"denied,omitempty"`
}

// APIAccessRule describes an access rule for allowing a Dapr API to be enabled and accessible by an app.
type APIAccessRule struct {
	Name     string                `json:"name"`
	Version  string                `json:"version"`
	Protocol APIAccessRuleProtocol `json:"protocol"`
}

// APIAccessRules is a list of API access rules (allowlist or denylist).
type APIAccessRules []APIAccessRule

// APIAccessRuleProtocol is the type for the protocol in APIAccessRules
type APIAccessRuleProtocol string

const (
	APIAccessRuleProtocolHTTP APIAccessRuleProtocol = "http"
	APIAccessRuleProtocolGRPC APIAccessRuleProtocol = "grpc"
)

// GetRulesByProtocol returns a list of APIAccessRule objects for a protocol
// The result is a map where the key is in the format "<version>/<endpoint>"
func (r APIAccessRules) GetRulesByProtocol(protocol APIAccessRuleProtocol) map[string]struct{} {
	res := make(map[string]struct{}, len(r))
	for _, v := range r {
		//nolint:gocritic
		if strings.ToLower(string(v.Protocol)) == string(protocol) {
			key := v.Version + "/" + v.Name
			res[key] = struct{}{}
		}
	}
	return res
}

type HandlerSpec struct {
	Name         string       `json:"name,omitempty"     yaml:"name,omitempty"`
	Type         string       `json:"type,omitempty"     yaml:"type,omitempty"`
	Version      string       `json:"version,omitempty"  yaml:"version,omitempty"`
	SelectorSpec SelectorSpec `json:"selector,omitzero" yaml:"selector,omitempty"`
}

// LogName returns the name of the handler that can be used in logging.
func (h HandlerSpec) LogName() string {
	return utils.ComponentLogName(h.Name, h.Type, h.Version)
}

type SelectorSpec struct {
	Fields []SelectorField `json:"fields,omitempty" yaml:"fields,omitempty"`
}

type SelectorField struct {
	Field string `json:"field" yaml:"field"`
	Value string `json:"value" yaml:"value"`
}

type TracingSpec struct {
	SamplingRate string      `json:"samplingRate,omitempty" yaml:"samplingRate,omitempty"`
	Stdout       bool        `json:"stdout,omitempty" yaml:"stdout,omitempty"`
	Zipkin       *ZipkinSpec `json:"zipkin,omitempty" yaml:"zipkin,omitempty"`
	Otel         *OtelSpec   `json:"otel,omitempty" yaml:"otel,omitempty"`
}

// ZipkinSpec defines Zipkin exporter configurations.
type ZipkinSpec struct {
	EndpointAddress string `json:"endpointAddress,omitempty" yaml:"endpointAddress,omitempty"`
}

// OtelSpec defines Otel exporter configurations.
type OtelSpec struct {
	Protocol        string `json:"protocol,omitempty" yaml:"protocol,omitempty"`
	EndpointAddress string `json:"endpointAddress,omitempty" yaml:"endpointAddress,omitempty"`
	// Defaults to true
	IsSecure *bool `json:"isSecure,omitempty" yaml:"isSecure,omitempty"`
	// Headers to add to the OTLP trace exporter request
	Headers []string `json:"headers,omitempty" yaml:"headers,omitempty"`
	// Timeout for the OTLP trace exporter request
	Timeout *time.Duration `json:"timeout,omitempty" yaml:"timeout,omitempty"`
}

// GetIsSecure returns true if the connection should be secured.
func (o *OtelSpec) GetIsSecure() bool {
	// Defaults to true if nil
	return o.IsSecure == nil || *o.IsSecure
}

// UnmarshalJSON handles both the internal config format
// and the Kubernetes CRD format sent by the operator.
func (o *OtelSpec) UnmarshalJSON(data []byte) error {
	var crd configapi.OtelSpec
	if err := json.Unmarshal(data, &crd); err != nil {
		return err
	}

	o.Protocol = crd.Protocol
	o.EndpointAddress = crd.EndpointAddress
	o.IsSecure = crd.IsSecure

	if crd.Headers != nil {
		o.Headers = make([]string, 0, len(crd.Headers))
		for _, p := range crd.Headers {
			o.Headers = append(o.Headers, p.Name+"="+p.Value.String())
		}
	}

	if crd.Timeout != nil {
		d := crd.Timeout.Duration
		o.Timeout = &d
	}

	return nil
}

// MetricSpec configuration for metrics.
type MetricSpec struct {
	// Defaults to true
	Enabled          *bool       `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	RecordErrorCodes *bool       `json:"recordErrorCodes,omitempty"  yaml:"recordErrorCodes,omitempty"`
	HTTP             *MetricHTTP `json:"http,omitempty" yaml:"http,omitempty"`
	// Latency distribution buckets. If not set, the default buckets are used.
	LatencyDistributionBuckets *[]int `json:"latencyDistributionBuckets,omitempty" yaml:"latencyDistributionBuckets,omitempty"`
	// Workflow holds metrics options specific to workflow and activity metrics.
	Workflow *WorkflowMetrics `json:"workflow,omitempty" yaml:"workflow,omitempty"`
	Rules    []MetricsRule    `json:"rules,omitempty" yaml:"rules,omitempty"`
}

// WorkflowMetrics configures metrics options specific to workflows and activities.
type WorkflowMetrics struct {
	// LatencyDistributionBuckets overrides the latency distribution buckets used for the
	// workflow and activity execution latency histograms. If not set or empty, those
	// histograms fall back to the shared MetricSpec.LatencyDistributionBuckets.
	LatencyDistributionBuckets *[]int `json:"latencyDistributionBuckets,omitempty" yaml:"latencyDistributionBuckets,omitempty"`
	// LatencyDistributionUnits is the unit the LatencyDistributionBuckets values are
	// expressed in (for example "1ms" or "1s"). It defaults to milliseconds. The buckets
	// are scaled into the milliseconds the histograms are recorded in.
	LatencyDistributionUnits *time.Duration `json:"latencyDistributionUnits,omitempty" yaml:"latencyDistributionUnits,omitempty"`
}

// UnmarshalJSON handles the Kubernetes CRD JSON format sent by the operator,
// where LatencyDistributionUnits is encoded as a metav1.Duration string (for
// example "1s" or "1ms"). Standalone configuration files parsed via YAML use the
// YAML unmarshaling path instead, which handles Go duration strings natively.
func (w *WorkflowMetrics) UnmarshalJSON(data []byte) error {
	// alias drops WorkflowMetrics's methods to avoid recursing into this
	// UnmarshalJSON. The embedded *alias decodes every other field normally,
	// while the shallower LatencyDistributionUnits field shadows the alias's
	// *time.Duration field so the metav1.Duration string form decodes.
	type alias WorkflowMetrics
	aux := &struct {
		LatencyDistributionUnits *metav1.Duration `json:"latencyDistributionUnits,omitempty"`
		*alias
	}{
		alias: (*alias)(w),
	}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if aux.LatencyDistributionUnits != nil {
		d := aux.LatencyDistributionUnits.Duration
		w.LatencyDistributionUnits = &d
	}

	return nil
}

// GetEnabled returns true if metrics are enabled.
func (m MetricSpec) GetEnabled() bool {
	// Defaults to true if nil
	return m.Enabled == nil || *m.Enabled
}

// GetHTTPIncreasedCardinality returns true if increased cardinality is enabled for HTTP metrics
func (m MetricSpec) GetHTTPIncreasedCardinality(log logger.Logger) bool {
	if m.HTTP == nil || m.HTTP.IncreasedCardinality == nil {
		log.Warn("'spec.metrics.http.increasedCardinality' is not set and defaults to 'true'. Set it to 'false' or configure 'pathMatching' to reduce the cardinality of HTTP metrics")
		return true
	}
	return *m.HTTP.IncreasedCardinality
}

// GetLatencyDistribution returns a *view.Aggregation to be used for latency histograms
func (m MetricSpec) GetLatencyDistribution(log logger.Logger) *view.Aggregation {
	defaultLatencyDistribution := []float64{1, 2, 3, 4, 5, 6, 8, 10, 13, 16, 20, 25, 30, 40, 50, 65, 80, 100, 130, 160, 200, 250, 300, 400, 500, 650, 800, 1_000, 2_000, 5_000, 10_000, 20_000, 50_000, 100_000}
	metricSpecBytes, err := json.Marshal(m)
	if err != nil {
		log.Errorf("Error marshalling metric spec to JSON: %s", err)
	}
	log.Infof("metric spec: %s", string(metricSpecBytes))
	if m.LatencyDistributionBuckets == nil || len(*m.LatencyDistributionBuckets) == 0 {
		// The default is defaultLatencyDistribution
		log.Infof("Using default latency distribution buckets: %v", defaultLatencyDistribution)
		return view.Distribution(defaultLatencyDistribution...)
	}
	log.Infof("Using custom latency distribution buckets: %v", *m.LatencyDistributionBuckets)
	buckets := make([]float64, len(*m.LatencyDistributionBuckets))
	for i, v := range *m.LatencyDistributionBuckets {
		buckets[i] = float64(v)
	}

	return view.Distribution(buckets...)
}

// GetWorkflowLatencyDistribution returns the *view.Aggregation to use for workflow
// latency histograms. When spec.metrics.workflow.latencyDistributionBuckets is set and
// non-empty it returns a distribution built from those buckets; otherwise it returns
// defaultDist (the shared latency distribution), making the workflow buckets an
// optional override that defaults to the shared histogram.
func (m MetricSpec) GetWorkflowLatencyDistribution(log logger.Logger, defaultDist *view.Aggregation) *view.Aggregation {
	if m.Workflow == nil || m.Workflow.LatencyDistributionBuckets == nil || len(*m.Workflow.LatencyDistributionBuckets) == 0 {
		return defaultDist
	}
	// Histograms are always recorded in milliseconds, so scale the configured
	// buckets from their unit (default millisecond) into milliseconds.
	unit := time.Millisecond
	if m.Workflow.LatencyDistributionUnits != nil && *m.Workflow.LatencyDistributionUnits > 0 {
		unit = *m.Workflow.LatencyDistributionUnits
	}
	scale := float64(unit) / float64(time.Millisecond)
	log.Infof("Using custom workflow latency distribution buckets: %v (unit: %s)", *m.Workflow.LatencyDistributionBuckets, unit)
	buckets := make([]float64, len(*m.Workflow.LatencyDistributionBuckets))
	for i, v := range *m.Workflow.LatencyDistributionBuckets {
		buckets[i] = float64(v) * scale
	}

	return view.Distribution(buckets...)
}

// GetHTTPExcludeVerbs returns true if exclude verbs is enabled for HTTP metrics
func (m MetricSpec) GetHTTPExcludeVerbs() bool {
	if m.HTTP == nil || m.HTTP.ExcludeVerbs == nil {
		// The default is false
		return false
	}
	return *m.HTTP.ExcludeVerbs
}

// GetHTTPPathMatching returns the path matching configuration for HTTP metrics
func (m MetricSpec) GetHTTPPathMatching() []string {
	if m.HTTP == nil {
		return nil
	}
	return m.HTTP.PathMatching
}

// GetRecordErrorCodes returns true if `recordErrorCodes` is enabled for metrics
func (m MetricSpec) GetRecordErrorCodes() bool {
	if m.RecordErrorCodes == nil {
		// The default is false
		return false
	}
	return *m.RecordErrorCodes
}

// MetricHTTP defines configuration for metrics for the HTTP server
type MetricHTTP struct {
	// If true (default), metrics for the HTTP server are collected with increased cardinality.
	// Set to false, or use pathMatching, to reduce cardinality.
	// +optional
	IncreasedCardinality *bool `json:"increasedCardinality,omitempty" yaml:"increasedCardinality,omitempty"`
	// +optional
	PathMatching []string `json:"pathMatching,omitempty" yaml:"pathMatching,omitempty"`
	// If true (default is false) HTTP verbs (e.g., GET, POST) are excluded from the metrics.
	// +optional
	ExcludeVerbs *bool `json:"excludeVerbs,omitempty" yaml:"excludeVerbs,omitempty"`
}

// MetricsRule defines configuration options for a metric.
type MetricsRule struct {
	Name   string        `json:"name,omitempty"   yaml:"name,omitempty"`
	Labels []MetricLabel `json:"labels,omitempty" yaml:"labels,omitempty"`
}

// MetricsLabel defines an object that allows to set regex expressions for a label.
type MetricLabel struct {
	Name  string            `json:"name,omitempty"  yaml:"name,omitempty"`
	Regex map[string]string `json:"regex,omitempty" yaml:"regex,omitempty"`
}

// AppPolicySpec defines the policy data structure for each app.
type AppPolicySpec struct {
	AppName             string         `json:"appId,omitempty" yaml:"appId,omitempty"`
	DefaultAction       string         `json:"defaultAction,omitempty" yaml:"defaultAction,omitempty"`
	TrustDomain         string         `json:"trustDomain,omitempty" yaml:"trustDomain,omitempty"`
	Namespace           string         `json:"namespace,omitempty" yaml:"namespace,omitempty"`
	AppOperationActions []AppOperation `json:"operations,omitempty" yaml:"operations,omitempty"`
}

// AppOperation defines the data structure for each app operation.
type AppOperation struct {
	Operation string   `json:"name,omitempty" yaml:"name,omitempty"`
	HTTPVerb  []string `json:"httpVerb,omitempty" yaml:"httpVerb,omitempty"`
	Action    string   `json:"action,omitempty" yaml:"action,omitempty"`
}

// AccessControlSpec is the spec object in ConfigurationSpec.
type AccessControlSpec struct {
	DefaultAction string          `json:"defaultAction,omitempty" yaml:"defaultAction,omitempty"`
	TrustDomain   string          `json:"trustDomain,omitempty"   yaml:"trustDomain,omitempty"`
	AppPolicies   []AppPolicySpec `json:"policies,omitempty"      yaml:"policies,omitempty"`
}

type NameResolutionSpec struct {
	Component     string `json:"component,omitempty"     yaml:"component,omitempty"`
	Version       string `json:"version,omitempty"       yaml:"version,omitempty"`
	Configuration any    `json:"configuration,omitempty" yaml:"configuration,omitempty"`
}

// MTLSSpec defines mTLS configuration.
type MTLSSpec struct {
	Enabled                 bool   `json:"enabled,omitempty"                 yaml:"enabled,omitempty"`
	WorkloadCertTTL         string `json:"workloadCertTTL,omitempty"         yaml:"workloadCertTTL,omitempty"`
	AllowedClockSkew        string `json:"allowedClockSkew,omitempty"        yaml:"allowedClockSkew,omitempty"`
	SentryAddress           string `json:"sentryAddress,omitempty"           yaml:"sentryAddress,omitempty"`
	ControlPlaneTrustDomain string `json:"controlPlaneTrustDomain,omitempty" yaml:"controlPlaneTrustDomain,omitempty"`
	// Additional token validators to use.
	// When Dapr is running in Kubernetes mode, this is in addition to the built-in "kubernetes" validator.
	// In self-hosted mode, enabling a custom validator will disable the built-in "insecure" validator.
	TokenValidators []ValidatorSpec `json:"tokenValidators,omitempty" yaml:"tokenValidators,omitempty"`
}

// ValidatorSpec contains additional token validators to use.
type ValidatorSpec struct {
	// Name of the validator
	Name string `json:"name"`
	// Options for the validator, if any
	Options any `json:"options,omitempty"`
}

// OptionsMap returns the validator options as a map[string]string.
// If the options are empty, or if the conversion fails, returns nil.
func (v ValidatorSpec) OptionsMap() map[string]string {
	if v.Options == nil {
		return nil
	}

	return cast.ToStringMapString(v.Options)
}

// FeatureSpec defines which preview features are enabled.
type FeatureSpec struct {
	Name    Feature `json:"name"    yaml:"name"`
	Enabled bool    `json:"enabled" yaml:"enabled"`
}

// ComponentsSpec describes the configuration for Dapr components
type ComponentsSpec struct {
	// Denylist of component types that cannot be instantiated
	Deny []string `json:"deny,omitempty" yaml:"deny,omitempty"`
}

// WasmSpec describes the security profile for all Dapr Wasm components.
type WasmSpec struct {
	// Force enabling strict sandbox mode for all WASM components.
	// When this is enabled, WASM components always run in strict mode regardless of their configuration.
	// Strict mode enhances security of the WASM sandbox by limiting access to certain capabilities such as real-time clocks and random number generators.
	StrictSandbox bool `json:"strictSandbox,omitempty" yaml:"strictSandbox,omitempty"`
}

// GetStrictSandbox returns the value of StrictSandbox, with nil-checks.
func (w *WasmSpec) GetStrictSandbox() bool {
	return w != nil && w.StrictSandbox
}

// LoggingSpec defines the configuration for logging.
type LoggingSpec struct {
	// Configure API logging.
	APILogging *APILoggingSpec `json:"apiLogging,omitempty" yaml:"apiLogging,omitempty"`
}

// APILoggingSpec defines the configuration for API logging.
type APILoggingSpec struct {
	// Default value for enabling API logging. Sidecars can always override this by setting `--enable-api-logging` to true or false explicitly.
	// The default value is false.
	Enabled bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	// When enabled, obfuscates the values of URLs in HTTP API logs, logging the route name rather than the full path being invoked, which could contain PII.
	// Default: false.
	// This option has no effect if API logging is disabled.
	ObfuscateURLs bool `json:"obfuscateURLs,omitempty" yaml:"obfuscateURLs,omitempty"`
	// If true, health checks are not reported in API logs. Default: false.
	// This option has no effect if API logging is disabled.
	OmitHealthChecks bool `json:"omitHealthChecks,omitempty" yaml:"omitHealthChecks,omitempty"`
}

// LoadDefaultConfiguration returns the default config.
func LoadDefaultConfiguration() *Configuration {
	return &Configuration{
		Spec: ConfigurationSpec{
			TracingSpec: &TracingSpec{
				Otel: &OtelSpec{
					IsSecure: new(true),
				},
			},
			MetricSpec: &MetricSpec{
				Enabled: new(true),
			},
			AccessControlSpec: &AccessControlSpec{
				DefaultAction: AllowAccess,
				TrustDomain:   "public",
			},
		},
	}
}

// LoadStandaloneConfiguration gets the path to a config file and loads it into a configuration.
func LoadStandaloneConfiguration(configs ...string) (*Configuration, error) {
	conf := LoadDefaultConfiguration()

	// Load all config files and apply them on top of the default config.
	// Decoding a file replaces lists, so the actor state store bindings of
	// each file are collected and set once all files are decoded: every
	// file's bindings apply, and validation sees them together.
	var bindings []ActorStateStoreBinding
	for _, config := range configs {
		_, err := os.Stat(config)
		if err != nil {
			return nil, err
		}

		b, err := os.ReadFile(config)
		if err != nil {
			return nil, err
		}

		// Parse environment variables from yaml
		b = []byte(os.ExpandEnv(string(b)))

		if conf.Spec.ActorsSpec != nil {
			conf.Spec.ActorsSpec.StateStores = nil
		}
		err = yaml.Unmarshal(b, conf)
		if err != nil {
			return nil, err
		}
		if conf.Spec.ActorsSpec != nil {
			bindings = append(bindings, conf.Spec.ActorsSpec.StateStores...)
		}
	}
	// A later file may set spec.actors to null, which drops the struct.
	if len(bindings) > 0 && conf.Spec.ActorsSpec == nil {
		conf.Spec.ActorsSpec = &ActorsSpec{}
	}
	if conf.Spec.ActorsSpec != nil {
		conf.Spec.ActorsSpec.StateStores = bindings
	}

	if err := conf.validate(); err != nil {
		return nil, err
	}

	conf.sortMetricsSpec()
	conf.SetDefaultFeatures()
	return conf, nil
}

// LoadKubernetesConfiguration gets configuration from the Kubernetes operator with a given name.
// Returns the processed Configuration and the raw configapi.Configuration resource.
func LoadKubernetesConfiguration(config string, namespace string, operatorClient operatorv1pb.OperatorClient) (*Configuration, *configapi.Configuration, error) {
	resp, err := operatorClient.GetConfiguration(context.Background(), &operatorv1pb.GetConfigurationRequest{
		Name:      config,
		Namespace: namespace,
	}, grpcRetry.WithMax(operatorMaxRetries), grpcRetry.WithPerRetryTimeout(operatorCallTimeout))
	if err != nil {
		return nil, nil, err
	}
	b := resp.GetConfiguration()
	if len(b) == 0 {
		return nil, nil, fmt.Errorf("configuration %s not found", config)
	}
	conf := LoadDefaultConfiguration()
	if err = json.Unmarshal(b, conf); err != nil {
		return nil, nil, err
	}

	// Also parse the raw API resource for use by the SIGHUP reconciler.
	var configResource configapi.Configuration
	if err = json.Unmarshal(b, &configResource); err != nil {
		return nil, nil, err
	}

	if err = conf.validate(); err != nil {
		return nil, nil, err
	}

	conf.sortMetricsSpec()
	conf.SetDefaultFeatures()
	return conf, &configResource, nil
}

// Update configuration from Otlp Environment Variables, if they exist.
func SetTracingSpecFromEnv(conf *Configuration) error {
	if conf.Spec.TracingSpec == nil {
		conf.Spec.TracingSpec = &TracingSpec{}
	}
	if conf.Spec.TracingSpec.Otel == nil {
		conf.Spec.TracingSpec.Otel = &OtelSpec{}
	}

	// If Otel Endpoint is already set, then don't override.
	if conf.Spec.TracingSpec.Otel.EndpointAddress != "" {
		return nil
	}

	var endpoint string
	if ep := os.Getenv(env.OtlpExporterTracesEndpoint); ep != "" {
		endpoint = ep
	} else if ep := os.Getenv(env.OtlpExporterEndpoint); ep != "" {
		endpoint = ep
	}

	if endpoint != "" {
		// remove "http://" or "https://" from the endpoint
		endpoint = strings.TrimPrefix(endpoint, "http://")
		endpoint = strings.TrimPrefix(endpoint, "https://")

		conf.Spec.TracingSpec.Otel.EndpointAddress = endpoint

		if conf.Spec.TracingSpec.SamplingRate == "" {
			conf.Spec.TracingSpec.SamplingRate = "1"
		}

		// The OTLP attribute allows 'grpc', 'http/protobuf', or 'http/json'.
		// Dapr setting can only be 'grpc' or 'http'.
		var protocol string
		if p := os.Getenv(env.OtlpExporterTracesProtocol); p != "" {
			protocol = p
		} else if p := os.Getenv(env.OtlpExporterProtocol); p != "" {
			protocol = p
		}

		if strings.HasPrefix(protocol, "http") {
			conf.Spec.TracingSpec.Otel.Protocol = "http"
		} else {
			conf.Spec.TracingSpec.Otel.Protocol = "grpc"
		}

		if insecure := os.Getenv(env.OtlpExporterInsecure); insecure == "true" {
			conf.Spec.TracingSpec.Otel.IsSecure = new(false)
		}
	}

	var headers string
	if h := os.Getenv(env.OtlpExporterTracesHeaders); h != "" {
		headers = h
	} else if h := os.Getenv(env.OtlpExporterHeaders); h != "" {
		headers = h
	}

	if headers != "" {
		headersMap, err := StringToHeader(headers)
		if err != nil {
			return err
		}
		for name, value := range headersMap {
			conf.Spec.TracingSpec.Otel.Headers = append(conf.Spec.TracingSpec.Otel.Headers, name+"="+value)
		}
	}

	var timeoutMs int
	if t := os.Getenv(env.OtlpExporterTracesTimeout); t != "" {
		ti, err := strconv.Atoi(t)
		if err != nil {
			return err
		}
		timeoutMs = ti
	} else if t := os.Getenv(env.OtlpExporterTimeout); t != "" {
		ti, err := strconv.Atoi(t)
		if err != nil {
			return err
		}
		timeoutMs = ti
	}

	if timeoutMs > 0 {
		timeout := time.Duration(timeoutMs) * time.Millisecond
		conf.Spec.TracingSpec.Otel.Timeout = &timeout
	}
	return nil
}

// IsSecretAllowed Check if the secret is allowed to be accessed.
func (c SecretsScope) IsSecretAllowed(key string) bool {
	// By default, set allow access for the secret store.
	access := AllowAccess
	// Check and set deny access.
	if strings.EqualFold(c.DefaultAccess, DenyAccess) {
		access = DenyAccess
	}

	// If the allowedSecrets list is not empty then check if the access is specifically allowed for this key.
	if len(c.AllowedSecrets) != 0 {
		return containsKey(c.AllowedSecrets, key)
	}

	// Check key in deny list if deny list is present for the secret store.
	// If the specific key is denied, then alone deny access.
	if deny := containsKey(c.DeniedSecrets, key); deny {
		return !deny
	}

	// Check if defined default access is allow.
	return access == AllowAccess
}

// Runs Binary Search on a sorted list of strings to find a key.
func containsKey(s []string, key string) bool {
	index := sort.SearchStrings(s, key)

	return index < len(s) && s[index] == key
}

// LoadFeatures loads the list of enabled features, from the Configuration spec and from the buildinfo.
func (c *Configuration) LoadFeatures() {
	forced := buildinfo.Features()
	c.featuresEnabled = make(map[Feature]struct{}, len(c.Spec.Features)+len(forced))
	for _, feature := range c.Spec.Features {
		if feature.Name == "" {
			continue
		}

		// If the feature is disabled in configuration, remove it from the list of default enabled features if it exists
		if !feature.Enabled {
			_, exists := c.featuresEnabled[feature.Name]
			if exists {
				delete(c.featuresEnabled, feature.Name)
			}
			continue
		}

		c.featuresEnabled[feature.Name] = struct{}{}
	}
	for _, v := range forced {
		if v == "" {
			continue
		}
		c.featuresEnabled[Feature(v)] = struct{}{}
	}
}

// IsFeatureEnabled returns true if a Feature (such as a preview) is enabled.
func (c Configuration) IsFeatureEnabled(target Feature) (enabled bool) {
	_, enabled = c.featuresEnabled[target]
	return enabled
}

// EnabledFeatures returns the list of features that have been enabled.
func (c Configuration) EnabledFeatures() []string {
	features := make([]string, len(c.featuresEnabled))
	i := 0
	for f := range c.featuresEnabled {
		features[i] = string(f)
		i++
	}
	return features[:i]
}

// GetTracingSpec returns the tracing spec.
// It's a short-hand that includes nil-checks for safety.
func (c Configuration) GetTracingSpec() TracingSpec {
	if c.Spec.TracingSpec == nil {
		return TracingSpec{}
	}
	return *c.Spec.TracingSpec
}

// GetMTLSSpec returns the mTLS spec.
// It's a short-hand that includes nil-checks for safety.
func (c Configuration) GetMTLSSpec() MTLSSpec {
	if c.Spec.MTLSSpec == nil {
		return MTLSSpec{}
	}
	return *c.Spec.MTLSSpec
}

// GetMetricsSpec returns the metrics spec.
// It's a short-hand that includes nil-checks for safety.
func (c Configuration) GetMetricsSpec() MetricSpec {
	if c.Spec.MetricSpec == nil {
		return MetricSpec{}
	}
	return *c.Spec.MetricSpec
}

// GetAPISpec returns the API spec.
// It's a short-hand that includes nil-checks for safety.
func (c Configuration) GetAPISpec() APISpec {
	if c.Spec.APISpec == nil {
		return APISpec{}
	}
	return *c.Spec.APISpec
}

// GetLoggingSpec returns the Logging spec.
// It's a short-hand that includes nil-checks for safety.
func (c Configuration) GetLoggingSpec() LoggingSpec {
	if c.Spec.LoggingSpec == nil {
		return LoggingSpec{}
	}
	return *c.Spec.LoggingSpec
}

// GetAPILoggingSpec returns the Logging.APILogging spec.
// It's a short-hand that includes nil-checks for safety.
func (c Configuration) GetAPILoggingSpec() APILoggingSpec {
	if c.Spec.LoggingSpec == nil || c.Spec.LoggingSpec.APILogging == nil {
		return APILoggingSpec{}
	}
	return *c.Spec.LoggingSpec.APILogging
}

// ToYAML returns the Configuration represented as YAML.
func (c *Configuration) ToYAML() (string, error) {
	b, err := yaml.Marshal(c)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// String implements fmt.Stringer and is used for debugging. It returns the Configuration object encoded as YAML.
func (c *Configuration) String() string {
	enc, err := c.ToYAML()
	if err != nil {
		return "Failed to marshal Configuration object to YAML: " + err.Error()
	}
	return enc
}

// Apply .metrics if set. If not, retain .metric.
func (c *Configuration) sortMetricsSpec() {
	if c.Spec.MetricsSpec == nil {
		return
	}

	if c.Spec.MetricsSpec.Enabled != nil {
		c.Spec.MetricSpec.Enabled = c.Spec.MetricsSpec.Enabled
	}

	if len(c.Spec.MetricsSpec.Rules) > 0 {
		c.Spec.MetricSpec.Rules = c.Spec.MetricsSpec.Rules
	}

	if c.Spec.MetricsSpec.HTTP != nil {
		c.Spec.MetricSpec.HTTP = c.Spec.MetricsSpec.HTTP
	}

	if c.Spec.MetricsSpec.LatencyDistributionBuckets != nil {
		c.Spec.MetricSpec.LatencyDistributionBuckets = c.Spec.MetricsSpec.LatencyDistributionBuckets
	}

	if c.Spec.MetricsSpec.Workflow != nil {
		c.Spec.MetricSpec.Workflow = c.Spec.MetricsSpec.Workflow
	}

	if c.Spec.MetricsSpec.RecordErrorCodes != nil {
		c.Spec.MetricSpec.RecordErrorCodes = c.Spec.MetricsSpec.RecordErrorCodes
	}
}

// validate validates a loaded configuration. It is the single validation
// entry point shared by the standalone and Kubernetes loaders.
func (c *Configuration) validate() error {
	if err := c.sortAndValidateSecretsConfiguration(); err != nil {
		return err
	}
	if err := c.validateWorkflowSpec(); err != nil {
		return err
	}
	return c.Spec.ActorsSpec.Validate()
}

// Validate the secrets configuration and sort to the allowed and denied lists if present.
func (c *Configuration) sortAndValidateSecretsConfiguration() error {
	if c.Spec.Secrets == nil {
		return nil
	}

	set := sets.NewString()
	for _, scope := range c.Spec.Secrets.Scopes {
		// validate scope
		if set.Has(scope.StoreName) {
			return fmt.Errorf("%s storeName is repeated in secrets configuration", scope.StoreName)
		}
		if scope.DefaultAccess != "" &&
			!strings.EqualFold(scope.DefaultAccess, AllowAccess) &&
			!strings.EqualFold(scope.DefaultAccess, DenyAccess) {
			return fmt.Errorf("defaultAccess %s can be either allow or deny", scope.DefaultAccess)
		}
		set.Insert(scope.StoreName)

		// modify scope
		sort.Strings(scope.AllowedSecrets)
		sort.Strings(scope.DeniedSecrets)
	}

	return nil
}

func (c *Configuration) SetDefaultFeatures() {
	if c.Spec.Features == nil {
		c.Spec.Features = make([]FeatureSpec, 0)
	}

	for feature, enabled := range defaultFeatures {
		featureSpecExists := false
		for _, featureSpec := range c.Spec.Features {
			if featureSpec.Name == feature {
				featureSpecExists = true
				break
			}
		}
		if !featureSpecExists {
			c.Spec.Features = append(c.Spec.Features, FeatureSpec{
				Name:    feature,
				Enabled: enabled,
			})
		}
	}
}

// ToYAML returns the ConfigurationSpec represented as YAML.
func (c ConfigurationSpec) ToYAML() (string, error) {
	b, err := yaml.Marshal(&c)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// String implements fmt.Stringer and is used for debugging. It returns the Configuration object encoded as YAML.
func (c ConfigurationSpec) String() string {
	enc, err := c.ToYAML()
	if err != nil {
		return fmt.Sprintf("Failed to marshal ConfigurationSpec object to YAML: %v", err)
	}
	return enc
}

// StringToHeader converting a string to a map of headers.
// example: header1=value1,header2=value2
// For the exact consistent experience of parsing configuration values
// and due to the function being in the internal package, we cannot use it directly.
// The function was copied and adapted from OpenTelemetry:
// https://github.com/open-telemetry/opentelemetry-go/blob/f4e20525957b6b8177175c57bd4ede5ba591f716/internal/shared/otlp/envconfig/envconfig.go.tmpl#L157
// modified to return an error if the header is not valid.
func StringToHeader(value string) (map[string]string, error) {
	headersPairs := strings.Split(value, ",")
	headers := make(map[string]string)

	for _, header := range headersPairs {
		n, v, found := strings.Cut(header, "=")
		if !found {
			return nil, errors.New("missing '=' parse headers input" + header)
		}

		trimmedName := strings.TrimSpace(n)

		// Validate the key.
		if !isValidHeaderKey(trimmedName) {
			return nil, errors.New("invalid header key" + trimmedName)
		}

		// Only decode the value.
		value, err := url.PathUnescape(v)
		if err != nil {
			return nil, errors.Join(err, errors.New("escape header value"+v))
		}
		trimmedValue := strings.TrimSpace(value)

		headers[trimmedName] = trimmedValue
	}

	return headers, nil
}

// For the exact consistent experience of parsing configuration values
// and due to the function being in the internal package, we cannot use it directly.
// The function was copied from OpenTelemetry:
// https://github.com/open-telemetry/opentelemetry-go/blob/f4e20525957b6b8177175c57bd4ede5ba591f716/internal/shared/otlp/envconfig/envconfig.go.tmpl#L198
func isValidHeaderKey(key string) bool {
	if key == "" {
		return false
	}
	for _, c := range key {
		if !isTokenChar(c) {
			return false
		}
	}
	return true
}

// For the exact consistent experience of parsing configuration values
// and due to the function being in the internal package, we cannot use it directly.
// The function was copied from OpenTelemetry:
// https://github.com/open-telemetry/opentelemetry-go/blob/f4e20525957b6b8177175c57bd4ede5ba591f716/internal/shared/otlp/envconfig/envconfig.go.tmpl#L210C1-L215C2
func isTokenChar(c rune) bool {
	return c <= unicode.MaxASCII && (unicode.IsLetter(c) ||
		unicode.IsDigit(c) ||
		c == '!' || c == '#' || c == '$' || c == '%' || c == '&' || c == '\'' || c == '*' ||
		c == '+' || c == '-' || c == '.' || c == '^' || c == '_' || c == '`' || c == '|' || c == '~')
}
