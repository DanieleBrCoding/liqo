package shadowendpointslicectrl

import (
	"context"
	"testing"

	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	liqov1beta1 "github.com/liqotech/liqo/apis/core/v1beta1"
	offloadingv1beta1 "github.com/liqotech/liqo/apis/offloading/v1beta1"
	"github.com/liqotech/liqo/pkg/consts"
	"github.com/liqotech/liqo/pkg/virtualKubelet/forge"
)

type applyTestClient struct{ client.Client }

func (c applyTestClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if patch.Type() != types.ApplyPatchType {
		return c.Client.Patch(ctx, obj, patch, opts...)
	}
	data, err := patch.Data(obj)
	if err != nil {
		return err
	}
	return c.Client.Patch(ctx, obj, client.RawPatch(types.MergePatchType, data))
}

func TestUseIndirectPath(t *testing.T) {
	for _, tc := range []struct {
		name        string
		annotations map[string]string
		want        bool
	}{
		{"default direct", nil, false},
		{"latency preference", map[string]string{consts.LatencyPreferIndirectAnnotation: "true"}, true},
		{"network failover", map[string]string{consts.DirectConnectionFailoverAnnotation: "true"}, true},
		{"failover overrides direct preference", map[string]string{consts.DirectConnectionFailoverAnnotation: "true", consts.LatencyPreferIndirectAnnotation: "false"}, true},
		{"both", map[string]string{consts.DirectConnectionFailoverAnnotation: "true", consts.LatencyPreferIndirectAnnotation: "true"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := useIndirectPath(tc.annotations); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIndirectCompanionFollowsLatencyPreference(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := discoveryv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := offloadingv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	direct := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{
		Name: "server", Namespace: "demo",
		Annotations: map[string]string{consts.LatencyPreferIndirectAnnotation: "true"},
	}}
	shadow := &offloadingv1beta1.ShadowEndpointSlice{ObjectMeta: metav1.ObjectMeta{
		Name: "server", Namespace: "demo",
		Labels: map[string]string{discoveryv1.LabelServiceName: "demo-server"},
	}}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(direct, shadow).Build()
	r := &Reconciler{Client: client}
	name, active, err := r.getIndirectPathState(context.Background(), "server-indirect", "demo")
	if err != nil || name != "demo-server" || !active {
		t.Fatalf("expected active indirect companion for demo-server, got %q active=%v: %v", name, active, err)
	}
	delete(direct.Annotations, consts.LatencyPreferIndirectAnnotation)
	if err := client.Update(context.Background(), direct); err != nil {
		t.Fatal(err)
	}
	name, active, err = r.getIndirectPathState(context.Background(), "server-indirect", "demo")
	if err != nil || name != "demo-server" || active {
		t.Fatalf("expected inactive indirect companion, got %q active=%v: %v", name, active, err)
	}
}

func TestPathReadinessPreservesHealth(t *testing.T) {
	ready, serving, terminating := true, true, true
	original := discoveryv1.Endpoint{Conditions: discoveryv1.EndpointConditions{
		Ready: &ready, Serving: &serving, Terminating: &terminating,
	}}
	inactive := &discoveryv1.EndpointSlice{Endpoints: []discoveryv1.Endpoint{*original.DeepCopy()}}
	setPathReadiness(inactive, false)
	got := inactive.Endpoints[0].Conditions
	if *got.Ready || *got.Serving || !*got.Terminating {
		t.Fatalf("inactive endpoint should not be ready or serving: %+v", got)
	}
	active := &discoveryv1.EndpointSlice{Endpoints: []discoveryv1.Endpoint{*original.DeepCopy()}}
	setPathReadiness(active, true)
	if !*active.Endpoints[0].Conditions.Ready || !*active.Endpoints[0].Conditions.Serving {
		t.Fatal("active endpoint should retain its original health")
	}
	*active.Endpoints[0].Conditions.Ready = false
	setPathReadiness(active, true)
	if *active.Endpoints[0].Conditions.Ready {
		t.Fatal("selection must not make an unhealthy endpoint ready")
	}
}

func TestReconcilePathSelection(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{discoveryv1.AddToScheme, offloadingv1beta1.AddToScheme, liqov1beta1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	shadow := &offloadingv1beta1.ShadowEndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "demo",
			Labels:      map[string]string{forge.LiqoOriginClusterIDKey: "consumer", discoveryv1.LabelServiceName: "demo-server"},
			Annotations: map[string]string{consts.DirectConnectionDataAnnotationKey: `{"clstrIDtoAddrs":{"provider2":["10.202.1.13"]}}`}},
		Spec: offloadingv1beta1.ShadowEndpointSliceSpec{Template: offloadingv1beta1.EndpointSliceTemplate{
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.202.1.13"},
				Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true), Serving: ptr.To(true)}}},
		}},
	}
	indirect := shadow.DeepCopy()
	indirect.Name = "server-indirect"
	delete(indirect.Labels, discoveryv1.LabelServiceName)
	indirect.Labels[forge.IndirectEndpointSliceLabelKey] = "true"
	delete(indirect.Annotations, consts.DirectConnectionDataAnnotationKey)
	indirect.Spec.Template.Endpoints[0].Addresses[0] = "10.60.0.7"
	fc := &liqov1beta1.ForeignCluster{ObjectMeta: metav1.ObjectMeta{
		Name: "consumer", Labels: map[string]string{consts.RemoteClusterID: "consumer"},
	}, Spec: liqov1beta1.ForeignClusterSpec{ClusterID: "consumer"}}
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(shadow, indirect, fc).Build()
	r := &Reconciler{Client: applyTestClient{base}, Scheme: scheme}

	reconcile := func(name string) {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "demo", Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(directReady, indirectReady bool) {
		t.Helper()
		for _, tc := range []struct {
			name, address string
			ready         bool
		}{{"server", "10.202.1.13", directReady}, {"server-indirect", "10.60.0.7", indirectReady}} {
			var eps discoveryv1.EndpointSlice
			if err := base.Get(ctx, types.NamespacedName{Namespace: "demo", Name: tc.name}, &eps); err != nil {
				t.Fatal(err)
			}
			if eps.Labels[discoveryv1.LabelServiceName] != "demo-server" || len(eps.Endpoints) != 1 ||
				len(eps.Endpoints[0].Addresses) != 1 || eps.Endpoints[0].Addresses[0] != tc.address ||
				eps.Endpoints[0].Conditions.Ready == nil || *eps.Endpoints[0].Conditions.Ready != tc.ready ||
				eps.Endpoints[0].Conditions.Serving == nil || *eps.Endpoints[0].Conditions.Serving != tc.ready {
				t.Fatalf("unexpected %s EndpointSlice: %+v", tc.name, eps)
			}
		}
	}
	reconcile("server")
	reconcile("server-indirect")
	check(true, false)

	setAnnotations := func(annotations map[string]string) {
		t.Helper()
		var direct discoveryv1.EndpointSlice
		if err := base.Get(ctx, types.NamespacedName{Namespace: "demo", Name: "server"}, &direct); err != nil {
			t.Fatal(err)
		}
		direct.Annotations = annotations
		if err := base.Update(ctx, &direct); err != nil {
			t.Fatal(err)
		}
		reconcile("server")
		reconcile("server-indirect")
	}
	setAnnotations(map[string]string{consts.LatencyPreferIndirectAnnotation: "true"})
	check(false, true)
	setAnnotations(nil)
	check(true, false)
	setAnnotations(map[string]string{
		consts.DirectConnectionFailoverAnnotation: "true",
		consts.LatencyPreferIndirectAnnotation:    "false",
	})
	check(false, true)
	var unhealthy offloadingv1beta1.ShadowEndpointSlice
	if err := base.Get(ctx, types.NamespacedName{Namespace: "demo", Name: "server-indirect"}, &unhealthy); err != nil {
		t.Fatal(err)
	}
	unhealthy.Spec.Template.Endpoints[0].Conditions.Ready = ptr.To(false)
	unhealthy.Spec.Template.Endpoints[0].Conditions.Serving = ptr.To(false)
	if err := base.Update(ctx, &unhealthy); err != nil {
		t.Fatal(err)
	}
	reconcile("server-indirect")
	check(false, false)

	unhealthy.Spec.Template.Endpoints[0].Conditions.Ready = ptr.To(true)
	unhealthy.Spec.Template.Endpoints[0].Conditions.Serving = ptr.To(true)
	unhealthy.Spec.Template.Endpoints[0].Conditions.Terminating = ptr.To(true)
	if err := base.Update(ctx, &unhealthy); err != nil {
		t.Fatal(err)
	}
	var remote liqov1beta1.ForeignCluster
	if err := base.Get(ctx, types.NamespacedName{Name: "consumer"}, &remote); err != nil {
		t.Fatal(err)
	}
	remote.Status.Conditions = []liqov1beta1.Condition{{
		Type: liqov1beta1.APIServerStatusCondition, Status: liqov1beta1.ConditionStatusError,
	}}
	if err := base.Update(ctx, &remote); err != nil {
		t.Fatal(err)
	}
	reconcile("server")
	reconcile("server-indirect")
	check(false, false)
}
