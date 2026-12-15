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
	"reflect"
	"testing"
)

func TestParseConnectRouters(t *testing.T) {
	// Excerpt of `ovn-nbctl show` output: each router repeats its name on
	// the router line and on each of its port lines, plus one chassis.
	output := `
switch (12345)
    Port (67890)
        chassis: ["node-1"]
        type: router
        router-port: udn-cnc-cnc-70

connect_router_udn-cnc-cnc-70 (11111)
    Port (22222)
        chassis: ["node-1"]
        type: router
        router-port: udn-cnc-cnc-70
    Port (33333)
        type: patch
        router-port: patch_udn-cnc-cnc-70
        patch: patch_udn-cnc-cnc-70

connect_router_udn-cnc-cnc-71 (44444)
    Port (55555)
        chassis: ["node-1"]
        type: router
        router-port: udn-cnc-cnc-71
`
	want := map[string]bool{
		"connect_router_udn-cnc-cnc-70": true,
		"connect_router_udn-cnc-cnc-71": true,
	}
	if got := parseConnectRouters(output); !reflect.DeepEqual(got, want) {
		t.Fatalf("parseConnectRouters() = %v, want %v", got, want)
	}

	// No connect routers
	if got := parseConnectRouters("switch (1)\n    Port (2)\n"); len(got) != 0 {
		t.Fatalf("expected empty set, got %v", got)
	}
}
