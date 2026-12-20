/*
Copyright 2026 The Kubernetes Authors.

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

package controllers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/scope"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/services"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/services/mock_services"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
)

// createStartupParents prepares every prerequisite for a worker to reach its first EC2 lookup.
// The caller controls when the AWSMachine itself is created.
func createStartupParents(t *testing.T, c client.Client, namespace string) *infrav1.AWSMachine {
	t.Helper()
	g := NewWithT(t)
	cluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: namespace},
		Spec: clusterv1.ClusterSpec{InfrastructureRef: clusterv1.ContractVersionedObjectReference{
			APIGroup: infrav1.GroupVersion.Group, Kind: "AWSCluster", Name: "cluster",
		}},
	}
	g.Expect(c.Create(ctx, cluster)).To(Succeed())
	cluster.Status.Initialization.InfrastructureProvisioned = ptr.To(true)
	g.Expect(c.Status().Update(ctx, cluster)).To(Succeed())
	infra := &infrav1.AWSCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cluster.Name,
			Namespace:       namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, clusterv1.GroupVersion.WithKind("Cluster"))},
		},
		Spec: infrav1.AWSClusterSpec{Region: "us-east-1"},
	}
	g.Expect(c.Create(ctx, infra)).To(Succeed())
	infra.Status.Ready = true
	g.Expect(c.Status().Update(ctx, infra)).To(Succeed())

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bootstrap", Namespace: namespace},
		Data:       map[string][]byte{"value": []byte("bootstrap")},
	}
	g.Expect(c.Create(ctx, secret)).To(Succeed())
	parent := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker",
			Namespace: namespace,
			Labels:    map[string]string{clusterv1.ClusterNameLabel: cluster.Name},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName:       cluster.Name,
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{APIGroup: infrav1.GroupVersion.Group, Kind: "AWSMachine", Name: "worker"},
			Bootstrap:         clusterv1.Bootstrap{DataSecretName: &secret.Name},
		},
	}
	g.Expect(c.Create(ctx, parent)).To(Succeed())
	machine := &infrav1.AWSMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:            parent.Spec.InfrastructureRef.Name,
			Namespace:       namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, clusterv1.GroupVersion.WithKind("Machine"))},
		},
		Spec: infrav1.AWSMachineSpec{InstanceType: "m5.large"},
	}
	return machine
}

// TestAWSMachineStartupHandoff covers the first two reconciles after Paused is initialized.
func TestAWSMachineStartupHandoff(t *testing.T) {
	g := NewWithT(t)
	c := fake.NewClientBuilder().
		WithStatusSubresource(&clusterv1.Cluster{}, &infrav1.AWSCluster{}, &infrav1.AWSMachine{}).
		Build()
	machine := createStartupParents(t, c, "startup-test")
	g.Expect(c.Create(ctx, machine)).To(Succeed())

	ec2Mock := mock_services.NewMockEC2Interface(gomock.NewController(t))
	r := AWSMachineReconciler{
		Client:            c,
		ec2ServiceFactory: func(scope.EC2Scope) services.EC2Interface { return ec2Mock },
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(machine)}
	before := &infrav1.AWSMachine{}
	g.Expect(c.Get(ctx, req.NamespacedName, before)).To(Succeed())
	g.Expect(before.Status.Conditions).To(BeEmpty())

	// No mock expectations yet: any EC2 call on this pass fails the test.
	result, err := r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{Requeue: true}))
	after := &infrav1.AWSMachine{}
	g.Expect(c.Get(ctx, req.NamespacedName, after)).To(Succeed())
	g.Expect(v1beta1conditions.IsFalse(after, clusterv1beta1.PausedV1Beta2Condition)).To(BeTrue())
	g.Expect(after.ResourceVersion).NotTo(Equal(before.ResourceVersion))

	lookupReached := errors.New("reached first EC2 lookup")
	ec2Mock.EXPECT().GetRunningInstanceByTags(gomock.Any()).Return(nil, lookupReached)
	_, err = r.Reconcile(ctx, req)
	g.Expect(err).To(MatchError(lookupReached))
}

// TestAWSMachineStartupHandoffPaused ensures a paused machine does not reach EC2 after condition init.
func TestAWSMachineStartupHandoffPaused(t *testing.T) {
	g := NewWithT(t)
	c := fake.NewClientBuilder().
		WithStatusSubresource(&clusterv1.Cluster{}, &infrav1.AWSCluster{}, &infrav1.AWSMachine{}).
		Build()
	machine := createStartupParents(t, c, "startup-paused")
	machine.Annotations = map[string]string{clusterv1.PausedAnnotation: ""}
	g.Expect(c.Create(ctx, machine)).To(Succeed())

	ec2Mock := mock_services.NewMockEC2Interface(gomock.NewController(t))
	r := AWSMachineReconciler{
		Client:            c,
		ec2ServiceFactory: func(scope.EC2Scope) services.EC2Interface { return ec2Mock },
	}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(machine)}

	result, err := r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))
	after := &infrav1.AWSMachine{}
	g.Expect(c.Get(ctx, req.NamespacedName, after)).To(Succeed())
	g.Expect(v1beta1conditions.IsTrue(after, clusterv1beta1.PausedV1Beta2Condition)).To(BeTrue())

	// Still paused: a second reconcile must not touch EC2.
	result, err = r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{}))
}

// startupQueue wraps the default priority queue so tests can observe reconcile completion.
type startupQueue struct {
	priorityqueue.PriorityQueue[ctrl.Request]
	t          *testing.T
	reconciled chan struct{}
}

func (q *startupQueue) Add(req ctrl.Request) {
	q.t.Logf("enqueue %s", req)
	q.PriorityQueue.Add(req)
}

func (q *startupQueue) AddWithOpts(opts priorityqueue.AddOpts, reqs ...ctrl.Request) {
	q.t.Logf("enqueue %v (priority %d)", reqs, ptr.Deref(opts.Priority, 0))
	q.PriorityQueue.AddWithOpts(opts, reqs...)
}

func (q *startupQueue) Done(req ctrl.Request) {
	q.PriorityQueue.Done(req)
	q.t.Logf("finished reconcile %s", req)
	select {
	case q.reconciled <- struct{}{}:
	default:
	}
}

type startupObservations struct {
	reconciled chan struct{}
	lookup     chan time.Time
}

// startStartupController uses the suite's API server with a private cache, queue, and worker.
// Only the named namespace is watched. Periodic resyncs are disabled.
func startStartupController(t *testing.T, namespace string) startupObservations {
	t.Helper()
	g := NewWithT(t)
	seen := startupObservations{
		reconciled: make(chan struct{}, 1),
		lookup:     make(chan time.Time, 1),
	}
	mgr, err := ctrl.NewManager(testEnv.Config, ctrl.Options{
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{namespace: {}},
			SyncPeriod:        ptr.To(time.Duration(0)),
		},
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	g.Expect(err).NotTo(HaveOccurred())

	ec2Mock := mock_services.NewMockEC2Interface(gomock.NewController(t))
	ec2Mock.EXPECT().GetRunningInstanceByTags(gomock.Any()).DoAndReturn(func(ms *scope.MachineScope) (*infrav1.Instance, error) {
		t.Logf("first EC2 lookup for %s", ms.Name())
		// Assert on the reconciled object at lookup time; do not order against an
		// independent informer observer (handlers are not synchronized).
		g.Expect(v1beta1conditions.IsFalse(ms.AWSMachine, clusterv1beta1.PausedV1Beta2Condition)).To(BeTrue())
		seen.lookup <- time.Now()
		return nil, reconcile.TerminalError(errors.New("stop at EC2 lookup"))
	}).AnyTimes()
	r := AWSMachineReconciler{
		Client:            mgr.GetClient(),
		ec2ServiceFactory: func(scope.EC2Scope) services.EC2Interface { return ec2Mock },
	}
	g.Expect(r.SetupWithManager(ctx, mgr, controller.Options{
		SkipNameValidation: ptr.To(true),
		NewQueue: func(name string, limiter workqueue.TypedRateLimiter[ctrl.Request]) workqueue.TypedRateLimitingInterface[ctrl.Request] {
			q := priorityqueue.New(name, func(o *priorityqueue.Opts[ctrl.Request]) { o.RateLimiter = limiter })
			return &startupQueue{PriorityQueue: q, t: t, reconciled: seen.reconciled}
		},
	})).To(Succeed())

	runCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(runCtx) }()
	t.Cleanup(func() {
		cancel()
		g.Eventually(stopped, 10*time.Second).Should(Receive(BeNil()))
	})
	return seen
}

func TestAWSMachineStartupWatches(t *testing.T) {
	g := NewWithT(t)
	identity := createControllerIdentity(g)
	t.Cleanup(func() { g.Expect(testEnv.Cleanup(ctx, identity)).To(Succeed()) })

	tests := []struct {
		name             string
		createAfterStart bool
		attachOwnerLater bool
	}{
		{name: "before-start"},
		{name: "after-start", createAfterStart: true},
		{name: "late-owner", createAfterStart: true, attachOwnerLater: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ns, err := testEnv.CreateNamespace(ctx, "startup")
			g.Expect(err).NotTo(HaveOccurred())
			t.Cleanup(func() { g.Expect(testEnv.Cleanup(ctx, ns)).To(Succeed()) })
			machine := createStartupParents(t, testEnv.Client, ns.Name)
			if !tc.createAfterStart {
				g.Expect(testEnv.Create(ctx, machine)).To(Succeed())
			}
			seen := startStartupController(t, ns.Name)
			if tc.createAfterStart {
				g.Eventually(seen.reconciled, 10*time.Second).Should(Receive())
				owners := machine.OwnerReferences
				if tc.attachOwnerLater {
					machine.OwnerReferences = nil
				}
				g.Expect(testEnv.Create(ctx, machine)).To(Succeed())
				if tc.attachOwnerLater {
					g.Eventually(seen.reconciled, 10*time.Second).Should(Receive())
					before := machine.DeepCopy()
					machine.OwnerReferences = owners
					g.Expect(testEnv.Patch(ctx, machine, client.MergeFrom(before))).To(Succeed())
					t.Logf("attached owner to AWSMachine rv %s -> %s", before.ResourceVersion, machine.ResourceVersion)
				}
			}
			// Requeue after Paused init must reach EC2 without an unrelated wake event.
			g.Eventually(seen.lookup, 10*time.Second).Should(Receive())
		})
	}
}
