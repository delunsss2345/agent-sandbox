//go:build integration

// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controllers

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
)

func TestKindWorkerSuspendMissingPod(t *testing.T) {
	kubeconfig := os.Getenv("KUBECONFIG")
	require.NotEmpty(t, kubeconfig, "use the isolated kind QA kubeconfig")
	raw, err := clientcmd.LoadFromFile(kubeconfig)
	require.NoError(t, err)
	require.Equal(t, "kind-agent-sandbox-worker-qa", raw.CurrentContext)
	cfg, err := clientcmd.NewDefaultClientConfig(*raw, &clientcmd.ConfigOverrides{}).ClientConfig()
	require.NoError(t, err)

	// Share the REST transport with the cache so discovery and watch cannot
	// leave separate idle HTTP/2 connections after the test exits.
	httpClient, err := rest.HTTPClientFor(cfg)
	require.NoError(t, err)
	// Testing runs cleanups in reverse order: stop the cache, delete the
	// namespace using this client, then close the underlying connections.
	t.Cleanup(func() { utilnet.CloseIdleConnectionsFor(httpClient.Transport) })

	api, err := client.NewWithWatch(cfg, client.Options{Scheme: Scheme, HTTPClient: httpClient})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	defer cancel()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "sandbox-worker-qa-"}}
	require.NoError(t, api.Create(ctx, ns))
	namespace := ns.Name
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		require.NoError(t, client.IgnoreNotFound(api.Delete(cleanupCtx, ns)))
	})

	podCache, err := cache.New(cfg, cache.Options{
		Scheme:     Scheme,
		HTTPClient: httpClient,
		ByObject:   map[client.Object]cache.ByObject{&corev1.Pod{}: {Transform: PodCacheTransform}},
	})
	require.NoError(t, err)
	require.NoError(t, podCache.IndexField(ctx, &corev1.Pod{}, podSandboxNameHashIndex, podSandboxNameHashIndexer))
	cacheErr := make(chan error, 1)
	go func() { cacheErr <- podCache.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-cacheErr)
	})
	require.True(t, podCache.WaitForCacheSync(ctx))

	tests := []struct {
		id         string
		finalizers []string
	}{
		{id: "gone-404"},
		{id: "precondition-409"},
		{id: "transient-error"},
		{id: "terminating", finalizers: []string{"test.agents.x-k8s.io/keep"}},
	}
	for _, tc := range tests {
		t.Run(tc.id, func(t *testing.T) {
			podSpec := corev1.PodSpec{NodeSelector: map[string]string{"qa.agents.x-k8s.io/worker": "true"}, Containers: []corev1.Container{{Name: "task", Image: "registry.k8s.io/pause:3.10"}}}
			sandbox := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: tc.id, Namespace: namespace},
				Spec: sandboxv1beta1.SandboxSpec{
					OperatingMode:    sandboxv1beta1.SandboxOperatingModeSuspended,
					SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{Spec: podSpec}},
				},
			}
			require.NoError(t, api.Create(ctx, sandbox))
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: tc.id, Namespace: namespace,
				Labels:     map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(tc.id)},
				Finalizers: tc.finalizers,
			}, Spec: podSpec}
			require.NoError(t, ctrl.SetControllerReference(sandbox, pod, Scheme))
			require.NoError(t, api.Create(ctx, pod))
			var running corev1.Pod
			require.Eventually(t, func() bool {
				return api.Get(ctx, client.ObjectKeyFromObject(pod), &running) == nil &&
					running.Spec.NodeName != "" && running.Status.Phase == corev1.PodRunning &&
					len(running.Status.ContainerStatuses) == 1 && running.Status.ContainerStatuses[0].Ready
			}, 90*time.Second, 500*time.Millisecond, "sandbox payload did not run on a worker")
			workerName := running.Spec.NodeName
			var worker corev1.Node
			require.NoError(t, api.Get(ctx, client.ObjectKey{Name: workerName}, &worker))
			require.Equal(t, "true", worker.Labels["qa.agents.x-k8s.io/worker"])
			require.NotContains(t, worker.Labels, "node-role.kubernetes.io/control-plane")
			t.Logf("Sandbox %s Pod %s ran Ready on worker %s", sandbox.Name, pod.Name, workerName)

			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sandbox)}
			require.Eventually(t, func() bool {
				return podCache.Get(ctx, req.NamespacedName, &corev1.Pod{}) == nil
			}, 5*time.Second, 20*time.Millisecond, "Pod not observed in the informer")

			deleteAttempts, statusWrites := 0, 0
			transientErr := errors.New("injected transient delete failure")
			fc := interceptor.NewClient(api, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, isPod := obj.(*corev1.Pod); isPod {
						return podCache.Get(ctx, key, obj, opts...)
					}
					return c.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, pods := list.(*corev1.PodList); pods {
						return podCache.List(ctx, list, opts...)
					}
					return c.List(ctx, list, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, isPod := obj.(*corev1.Pod); !isPod {
						return c.Delete(ctx, obj, opts...)
					}
					deleteAttempts++
					switch tc.id {
					case "gone-404":
						require.NoError(t, api.Delete(ctx, obj, client.GracePeriodSeconds(0)))
						require.Eventually(t, func() bool {
							return k8serrors.IsNotFound(api.Get(ctx, client.ObjectKeyFromObject(obj), &corev1.Pod{}))
						}, 8*time.Second, 50*time.Millisecond)
						err := c.Delete(ctx, obj, opts...)
						require.True(t, k8serrors.IsNotFound(err), "second DELETE should yield 404, got %v", err)
						return err
					case "precondition-409":
						err := c.Delete(ctx, obj, append(opts, client.Preconditions{UID: new(types.UID("nonmatching-uid"))})...)
						require.True(t, k8serrors.IsConflict(err), "failed UID precondition should yield 409, got %v", err)
						return err
					case "transient-error":
						return transientErr
					default:
						return c.Delete(ctx, obj, opts...)
					}
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					err := c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
					if err == nil && subResource == "status" && client.ObjectKeyFromObject(obj) == req.NamespacedName {
						statusWrites++
					}
					return err
				},
			})
			r := &SandboxReconciler{Client: fc, Scheme: Scheme, Tracer: asmetrics.NewNoOp()}

			_, err := r.Reconcile(ctx, req)
			require.Equal(t, 1, deleteAttempts)
			live := &sandboxv1beta1.Sandbox{}
			require.NoError(t, api.Get(ctx, req.NamespacedName, live))
			suspended := meta.FindStatusCondition(live.Status.Conditions, string(sandboxv1beta1.SandboxConditionSuspended))
			livePod := &corev1.Pod{}
			switch tc.id {
			case "gone-404":
				require.NoError(t, err)
				require.True(t, k8serrors.IsNotFound(api.Get(ctx, req.NamespacedName, livePod)))
				require.NotNil(t, suspended)
				require.Equal(t, metav1.ConditionTrue, suspended.Status)
				require.Equal(t, sandboxv1beta1.SandboxReasonSuspendedPodTerminated, suspended.Reason)
				require.Equal(t, 1, statusWrites)
				version := live.ResourceVersion
				require.Eventually(t, func() bool {
					return k8serrors.IsNotFound(podCache.Get(ctx, req.NamespacedName, &corev1.Pod{}))
				}, 5*time.Second, 20*time.Millisecond, "Pod delete not observed in informer")
				_, err = r.Reconcile(ctx, req)
				require.NoError(t, err)
				require.Equal(t, 1, deleteAttempts, "no repeat DELETE after the cache observes the Pod is absent")
				require.Equal(t, 1, statusWrites, "second reconcile must not write unchanged status")
				require.NoError(t, api.Get(ctx, req.NamespacedName, live))
				require.Equal(t, version, live.ResourceVersion)
			case "precondition-409":
				require.True(t, k8serrors.IsConflict(err), "controller should propagate the actual API conflict, got %v", err)
				require.Nil(t, suspended)
				require.Zero(t, statusWrites, "do not publish stale status on a child write conflict")
				require.NoError(t, api.Get(ctx, req.NamespacedName, livePod))
			case "transient-error":
				require.ErrorIs(t, err, transientErr)
				require.NotNil(t, suspended)
				require.Equal(t, metav1.ConditionFalse, suspended.Status)
				ready := meta.FindStatusCondition(live.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
				require.NotNil(t, ready)
				require.Equal(t, sandboxv1beta1.SandboxReasonReconcilerError, ready.Reason)
				require.Equal(t, 1, statusWrites)
				require.NoError(t, api.Get(ctx, req.NamespacedName, livePod))
			case "terminating":
				require.NoError(t, err)
				require.NotNil(t, suspended)
				require.Equal(t, metav1.ConditionFalse, suspended.Status)
				require.Equal(t, sandboxv1beta1.SandboxReasonSuspendedPodTerminating, suspended.Reason)
				require.Equal(t, 1, statusWrites)
				require.NoError(t, api.Get(ctx, req.NamespacedName, livePod))
				require.False(t, livePod.DeletionTimestamp.IsZero())
			}
		})
	}
}
