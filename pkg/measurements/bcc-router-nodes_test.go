// Copyright 2025 The Kube-burner Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package measurements

import (
	"context"
	"maps"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

// fakeBCCClients returns clients for a cluster with the given router node selector in its BGPCloudConfiguration
// (none if nil) and one node per label set.
func fakeBCCClients(routerNodeSelector map[string]any, nodeLabels ...map[string]string) (*dynamicfake.FakeDynamicClient, *kubefake.Clientset) {
	scheme := runtime.NewScheme()
	listKinds := map[schema.GroupVersionResource]string{BGPCloudConfigurationGVR: "BGPCloudConfigurationList"}
	var objects []runtime.Object
	if routerNodeSelector != nil {
		objects = append(objects, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "networking.openshift.io/v1beta1",
			"kind":       "BGPCloudConfiguration",
			"metadata":   map[string]any{"name": "cluster"},
			"spec":       map[string]any{"routerNodeSelector": routerNodeSelector},
		}})
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, listKinds, objects...)

	var nodes []runtime.Object
	for i, l := range nodeLabels {
		nodes = append(nodes, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-" + string(rune('a'+i)), Labels: l}})
	}
	return dyn, kubefake.NewSimpleClientset(nodes...)
}

func TestResolveRouterNodeSelector(t *testing.T) {
	ctx := context.Background()
	underscoreNode := map[string]string{"bgp_router": "true"}
	aroNode := map[string]string{"bgp-router": "true"}

	tests := []struct {
		name     string
		crSel    map[string]any
		nodes    []map[string]string
		override string
		want     map[string]string
		wantErr  string
	}{
		{name: "from the BGPCloudConfiguration", crSel: map[string]any{"bgp_router": "true"}, nodes: []map[string]string{underscoreNode, underscoreNode},
			want: map[string]string{"bgp_router": "true"}},
		{name: "no BGPCloudConfiguration: default", nodes: []map[string]string{aroNode},
			want: map[string]string{"bgp-router": "true"}},
		{name: "empty routerNodeSelector: default", crSel: map[string]any{}, nodes: []map[string]string{aroNode},
			want: map[string]string{"bgp-router": "true"}},
		{name: "override wins over the BGPCloudConfiguration", crSel: map[string]any{"bgp_router": "true"}, nodes: []map[string]string{aroNode},
			override: "bgp-router=true", want: map[string]string{"bgp-router": "true"}},
		{name: "no node matches", crSel: map[string]any{"bgp_router": "true"}, nodes: []map[string]string{aroNode},
			wantErr: "no node matches the BGP router node selector bgp_router=true"},
		{name: "default matches no node", nodes: []map[string]string{underscoreNode},
			wantErr: "set --peer-removal-selector"},
		{name: "override is not key=value", nodes: []map[string]string{underscoreNode}, override: "bgp_router in (true)",
			wantErr: "invalid --peer-removal-selector"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dyn, clientSet := fakeBCCClients(tc.crSel, tc.nodes...)
			got, err := ResolveRouterNodeSelector(ctx, dyn, clientSet, tc.override)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveRouterNodeSelector: %v", err)
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("selector = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRemovalLabel(t *testing.T) {
	if k, v := removalLabel(map[string]string{"zone": "a", "bgp_router": "true"}); k != "bgp_router" || v != "true" {
		t.Errorf("removalLabel = %s=%s, want bgp_router=true (first key in sorted order)", k, v)
	}
	if k, _ := removalLabel(nil); k != "" {
		t.Errorf("removalLabel(nil) = %q, want empty", k)
	}
}
