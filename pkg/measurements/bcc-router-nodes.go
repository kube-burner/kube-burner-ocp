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
	"fmt"
	"slices"

	log "github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// BGPCloudConfigurationGVR identifies the BGP Cloud Connector's cluster-wide configuration (a singleton named cluster).
var BGPCloudConfigurationGVR = schema.GroupVersionResource{
	Group:    "networking.openshift.io",
	Version:  "v1beta1",
	Resource: "bgpcloudconfigurations",
}

const (
	bgpCloudConfigurationName = "cluster"
	// defaultRouterNodeSelector is used when the BGPCloudConfiguration cannot be read or sets no routerNodeSelector.
	defaultRouterNodeSelector = "bgp-router=true"
)

// ResolveRouterNodeSelector returns the labels that select the BGP router nodes, for the T6 peer removal:
// override if set (key=value pairs separated by commas), otherwise spec.routerNodeSelector of the
// BGPCloudConfiguration named cluster, which is what the BGP Cloud Connector itself uses, otherwise bgp-router=true.
// It fails if no node matches, since the peer removal could then not remove any peer.
func ResolveRouterNodeSelector(ctx context.Context, dyn dynamic.Interface, clientSet kubernetes.Interface, override string) (map[string]string, error) {
	selector, source, err := routerNodeSelector(ctx, dyn, override)
	if err != nil {
		return nil, err
	}
	nodes, err := clientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(selector).String()})
	if err != nil {
		return nil, fmt.Errorf("failed to list BGP router nodes: %w", err)
	}
	if len(nodes.Items) == 0 {
		return nil, fmt.Errorf("no node matches the BGP router node selector %s (%s); set --peer-removal-selector",
			labels.SelectorFromSet(selector), source)
	}
	log.Infof("T6 peer removal: BGP router nodes are selected by %s (%s), %d nodes match",
		labels.SelectorFromSet(selector), source, len(nodes.Items))
	return selector, nil
}

// routerNodeSelector returns the router node labels and where they came from, without checking any node.
func routerNodeSelector(ctx context.Context, dyn dynamic.Interface, override string) (selector map[string]string, source string, err error) {
	if override != "" {
		selector, err := parseRouterNodeSelector(override)
		if err != nil {
			return nil, "", fmt.Errorf("invalid --peer-removal-selector: %w", err)
		}
		return selector, "from --peer-removal-selector", nil
	}

	obj, err := dyn.Resource(BGPCloudConfigurationGVR).Get(ctx, bgpCloudConfigurationName, metav1.GetOptions{})
	if err == nil {
		var found bool
		selector, found, err = unstructured.NestedStringMap(obj.Object, "spec", "routerNodeSelector")
		if err == nil && found && len(selector) > 0 {
			return selector, "from BGPCloudConfiguration " + bgpCloudConfigurationName + " spec.routerNodeSelector", nil
		}
		if err == nil {
			err = fmt.Errorf("spec.routerNodeSelector is empty")
		}
	}
	log.Warnf("Cannot read the BGP router node selector from BGPCloudConfiguration %s (%v); using %s",
		bgpCloudConfigurationName, err, defaultRouterNodeSelector)
	selector, _ = parseRouterNodeSelector(defaultRouterNodeSelector)
	return selector, "default", nil
}

// parseRouterNodeSelector parses key=value pairs separated by commas. Only equality is supported, since the peer
// removal deselects a node by removing one of these labels.
func parseRouterNodeSelector(s string) (map[string]string, error) {
	selector, err := labels.ConvertSelectorToLabelsMap(s)
	if err != nil {
		return nil, err
	}
	if len(selector) == 0 {
		return nil, fmt.Errorf("no labels in %q", s)
	}
	return selector, nil
}

// removalLabel returns the label the peer removal deletes from a router node: the first key of selector in sorted
// order, so the choice is stable. Removing any one of the labels makes the node stop matching the selector.
func removalLabel(selector map[string]string) (key, value string) {
	keys := make([]string, 0, len(selector))
	for k := range selector {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if len(keys) == 0 {
		return "", ""
	}
	return keys[0], selector[keys[0]]
}
