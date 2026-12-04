/*
Copyright 2023 The Dapr Authors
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

package service

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dapr/dapr/pkg/injector/patcher"
)

// getInjectedComponentContainers implements GetInjectedComponentContainersFn and returns the list of injected component.
func (i *injector) getInjectedComponentContainers(appID string, namespace string) ([]corev1.Container, error) {
	// An empty namespace would list the Components of every namespace.
	if namespace == "" {
		return nil, errNamespaceRequired
	}

	// FIXME There is a potential issue with the components being fetched from the operator versus at runtime.
	// This would lead in two possible scenarios:
	// 1) If the component is not listed here but listed in runtime,
	// you may encounter runtime errors related to the missing container for the component's bootstrapping process.
	// However, due to Kubernetes' reconciling approach, this issue should resolve itself over time.
	// 2) If the component is listed here but not listed in runtime,
	// the pod will include a redundant container that should be removed when this code is executed again.
	// To resolve this issue, it is important to ensure that the same component list is used both here and in runtime,
	// such as by passing it as an environment variable or populating a volume with an init container.
	componentsList, err := i.daprClient.ComponentsV1alpha1().Components(namespace).List(metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("error when fetching components: %w", err)
	}
	return patcher.Injectable(appID, componentsList.Items), nil
}

var (
	errNamespaceRequired   = errors.New("namespace is required to inject pluggable components")
	errPodOwnerNotVerified = errors.New("pluggable components cannot be injected: the pod's controller owner could not be verified")
)

// verifyPodController checks that the pod's controller owner reference names
// an object which exists in the namespace with the same UID. The admission
// request cannot be authenticated as coming from the API server, and the
// injected component containers disclose the Component annotations of the
// namespace, so the caller must prove knowledge of an owner UID which can only
// be read with access to that namespace.
func (i *injector) verifyPodController(ctx context.Context, namespace string, pod *corev1.Pod) error {
	if namespace == "" {
		return errNamespaceRequired
	}

	ref := metav1.GetControllerOf(pod)
	if ref == nil {
		return errors.New("pluggable components can only be injected into pods owned by a controller")
	}

	var (
		owner metav1.Object
		err   error
	)
	opts := metav1.GetOptions{}
	switch ref.APIVersion + "/" + ref.Kind {
	case "apps/v1/ReplicaSet":
		owner, err = i.kubeClient.AppsV1().ReplicaSets(namespace).Get(ctx, ref.Name, opts)
	case "apps/v1/StatefulSet":
		owner, err = i.kubeClient.AppsV1().StatefulSets(namespace).Get(ctx, ref.Name, opts)
	case "apps/v1/DaemonSet":
		owner, err = i.kubeClient.AppsV1().DaemonSets(namespace).Get(ctx, ref.Name, opts)
	case "batch/v1/Job":
		owner, err = i.kubeClient.BatchV1().Jobs(namespace).Get(ctx, ref.Name, opts)
	case "v1/ReplicationController":
		owner, err = i.kubeClient.CoreV1().ReplicationControllers(namespace).Get(ctx, ref.Name, opts)
	default:
		return fmt.Errorf("pluggable components cannot be injected into pods owned by %s %s", ref.APIVersion, ref.Kind)
	}
	// The caller gets the same answer whether the owner could not be fetched,
	// for any reason, or its UID differs, so the response cannot be used to
	// probe for workload names. The cause is only logged.
	if err != nil {
		log.Warnf("Failed to fetch owner %s %s/%s of pod requesting pluggable components: %v", ref.Kind, namespace, ref.Name, err)
		return errPodOwnerNotVerified
	}

	if ref.UID == "" || owner.GetUID() != ref.UID {
		log.Warnf("Owner %s %s/%s of pod requesting pluggable components does not have the referenced UID", ref.Kind, namespace, ref.Name)
		return errPodOwnerNotVerified
	}

	return nil
}
