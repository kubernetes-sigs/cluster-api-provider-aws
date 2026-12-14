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
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/scope"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/services"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/services/mock_services"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
)

// createStartupParents prepares every prerequisite for a worker to reach its first EC2 lookup.
// The caller controls when the AWSMachine itself is created.
func createStartupParents(t *testing.T, c client.Client, namespace string) (*clusterv1.Machine, *infrav1.AWSMachine) {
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
	return parent, machine
}

// startupQueue delegates scheduling and deduplication to controller-runtime's default priority queue.
type startupQueue struct {
	priorityqueue.PriorityQueue[ctrl.Request]
	t             *testing.T
	reconciled    chan struct{}
	completed     atomic.Bool
	resyncEnqueue chan time.Time
}

func (q *startupQueue) Add(req ctrl.Request) {
	q.t.Logf("enqueue %s", req)
	q.PriorityQueue.Add(req)
}

func (q *startupQueue) AddWithOpts(opts priorityqueue.AddOpts, reqs ...ctrl.Request) {
	q.t.Logf("enqueue %v (priority %d)", reqs, ptr.Deref(opts.Priority, 0))
	// Initial-list items also have low priority, but all initial handlers sync before
	// the first worker starts. Only the parent Machine can resync in this test.
	if q.completed.Load() && ptr.Deref(opts.Priority, 0) == handler.LowPriority {
		select {
		case q.resyncEnqueue <- time.Now():
		default:
		}
	}
	q.PriorityQueue.AddWithOpts(opts, reqs...)
}

func (q *startupQueue) Done(req ctrl.Request) {
	q.completed.Store(true)
	q.PriorityQueue.Done(req)
	q.t.Logf("finished reconcile %s", req)
	select {
	case q.reconciled <- struct{}{}:
	default:
	}
}

type startupObservations struct {
	reconciled    chan struct{}
	condition     chan time.Time
	lookup        chan time.Time
	parentResync  chan string
	resyncEnqueue chan time.Time
}

// startStartupController uses the suite's API server with a private cache, queue, and worker.
// Only the named namespace is watched. A zero period disables periodic resyncs.
func startStartupController(t *testing.T, namespace string, parentPeriod time.Duration) startupObservations {
	t.Helper()
	g := NewWithT(t)
	seen := startupObservations{
		reconciled:    make(chan struct{}, 1),
		condition:     make(chan time.Time, 1),
		lookup:        make(chan time.Time, 1),
		parentResync:  make(chan string, 1),
		resyncEnqueue: make(chan time.Time, 1),
	}
	mgr, err := ctrl.NewManager(testEnv.Config, ctrl.Options{
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{namespace: {}},
			SyncPeriod:        ptr.To(time.Duration(0)),
			ByObject:          map[client.Object]cache.ByObject{&clusterv1.Machine{}: {SyncPeriod: &parentPeriod}},
		},
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	g.Expect(err).NotTo(HaveOccurred())

	ec2Mock := mock_services.NewMockEC2Interface(gomock.NewController(t))
	ec2Mock.EXPECT().GetRunningInstanceByTags(gomock.Any()).DoAndReturn(func(ms *scope.MachineScope) (*infrav1.Instance, error) {
		t.Logf("first EC2 lookup for %s", ms.Name())
		seen.lookup <- time.Now()
		return nil, reconcile.TerminalError(errors.New("stop at EC2 lookup"))
	})
	r := AWSMachineReconciler{
		Client:            mgr.GetClient(),
		ec2ServiceFactory: func(scope.EC2Scope) services.EC2Interface { return ec2Mock },
	}
	g.Expect(r.SetupWithManager(ctx, mgr, controller.Options{
		SkipNameValidation: ptr.To(true), // one isolated manager per subtest
		NewQueue: func(name string, limiter workqueue.TypedRateLimiter[ctrl.Request]) workqueue.TypedRateLimitingInterface[ctrl.Request] {
			q := priorityqueue.New(name, func(o *priorityqueue.Opts[ctrl.Request]) { o.RateLimiter = limiter })
			return &startupQueue{PriorityQueue: q, t: t, reconciled: seen.reconciled, resyncEnqueue: seen.resyncEnqueue}
		},
	})).To(Succeed())

	// Observe the cache independently of the controller's event listeners.
	informer, err := mgr.GetCache().GetInformer(ctx, &infrav1.AWSMachine{}, cache.BlockUntilSynced(false))
	g.Expect(err).NotTo(HaveOccurred())
	_, err = informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj any) {
			oldMachine, newMachine := oldObj.(*infrav1.AWSMachine), newObj.(*infrav1.AWSMachine)
			if !v1beta1conditions.Has(oldMachine, "Paused") && v1beta1conditions.IsFalse(newMachine, "Paused") {
				t.Logf("AWSMachine rv %s -> %s, Paused=False", oldMachine.ResourceVersion, newMachine.ResourceVersion)
				seen.condition <- time.Now()
			}
		},
	})
	g.Expect(err).NotTo(HaveOccurred())
	if parentPeriod > 0 {
		parentInformer, err := mgr.GetCache().GetInformer(ctx, &clusterv1.Machine{}, cache.BlockUntilSynced(false))
		g.Expect(err).NotTo(HaveOccurred())
		_, err = parentInformer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
			UpdateFunc: func(oldObj, newObj any) {
				oldRV, newRV := oldObj.(*clusterv1.Machine).ResourceVersion, newObj.(*clusterv1.Machine).ResourceVersion
				if oldRV == newRV {
					t.Logf("parent Machine resync, unchanged rv %s", newRV)
					select {
					case seen.parentResync <- newRV:
					default:
					}
				}
			},
		})
		g.Expect(err).NotTo(HaveOccurred())
	}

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
		parentPeriod     time.Duration
	}{
		{name: "before-start"},
		{name: "after-start", createAfterStart: true},
		{name: "late-owner", createAfterStart: true, attachOwnerLater: true},
		{name: "parent-resync", parentPeriod: 2 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ns, err := testEnv.CreateNamespace(ctx, "startup")
			g.Expect(err).NotTo(HaveOccurred())
			t.Cleanup(func() { g.Expect(testEnv.Cleanup(ctx, ns)).To(Succeed()) })
			parent, machine := createStartupParents(t, testEnv.Client, ns.Name)
			if !tc.createAfterStart {
				g.Expect(testEnv.Create(ctx, machine)).To(Succeed())
			}
			seen := startStartupController(t, ns.Name, tc.parentPeriod)
			if tc.createAfterStart {
				// Wait for the pre-existing parent's request for the absent child to finish.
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
			var conditionObserved time.Time
			g.Eventually(seen.condition, 10*time.Second).Should(Receive(&conditionObserved))
			g.Eventually(seen.reconciled, 10*time.Second).Should(Receive())
			var wakeTime time.Time
			if tc.parentPeriod > 0 {
				// All fixture writes precede startup. Only the Machine informer has a resync timer.
				g.Eventually(seen.parentResync, 10*time.Second).Should(Receive(Equal(parent.ResourceVersion)))
				g.Eventually(seen.resyncEnqueue, 10*time.Second).Should(Receive(&wakeTime))
			} else {
				g.Consistently(seen.reconciled, time.Second).ShouldNot(Receive())
				g.Expect(seen.lookup).ShouldNot(Receive())
				before := parent.DeepCopy()
				parent.Annotations = map[string]string{"startup-test": "wake"}
				wakeTime = time.Now()
				g.Expect(testEnv.Patch(ctx, parent, client.MergeFrom(before))).To(Succeed())
				t.Logf("patched parent Machine rv %s -> %s", before.ResourceVersion, parent.ResourceVersion)
			}
			var lookupTime time.Time
			g.Eventually(seen.lookup, 10*time.Second).Should(Receive(&lookupTime))
			g.Expect(lookupTime).To(BeTemporally(">=", wakeTime))
			t.Logf("condition observed to lookup %s; wake to lookup %s", lookupTime.Sub(conditionObserved), lookupTime.Sub(wakeTime))
		})
	}
}
