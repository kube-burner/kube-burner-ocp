// Copyright 2026 The Kube-burner Authors.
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

package clusterhealth

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	discoveryfake "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func TestHasOpenShiftAPI(t *testing.T) {
	tests := []struct {
		name          string
		resources     []*metav1.APIResourceList
		wantOpenShift bool
	}{
		{
			name: "upstream Kubernetes",
		},
		{
			name: "OpenShift",
			resources: []*metav1.APIResourceList{
				{
					GroupVersion: "config.openshift.io/v1",
				},
			},
			wantOpenShift: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset()
			discovery := clientset.Discovery().(*discoveryfake.FakeDiscovery)
			discovery.Resources = tt.resources

			if got := hasOpenShiftAPI(clientset); got != tt.wantOpenShift {
				t.Fatalf("hasOpenShiftAPI() = %v, want %v", got, tt.wantOpenShift)
			}
		})
	}
}
